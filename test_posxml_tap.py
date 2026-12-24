"""Startet den Broker als Prozess vor einem Fake-Ziel:  python3 -m unittest -v

Mit BROKER=/pfad/zum/programm wird statt der Python- die kompilierte Version getestet.
"""
import json
import os
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time
import unittest
from datetime import date, timedelta
from pathlib import Path

BROKER = ([os.environ["BROKER"]] if "BROKER" in os.environ
          else [sys.executable, str(Path(__file__).with_name("posxml_tap.py"))])
WINDOWS = sys.platform == "win32"


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def read_all(sock):
    out = b""
    while data := sock.recv(65536):
        out += data
    return out


class BrokerTest(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.TemporaryDirectory()
        self.addCleanup(self.tmp.cleanup)
        self.target = socket.create_server(("127.0.0.1", 0))
        self.addCleanup(self.target.close)
        self.port = free_port()

    def start(self, *extra, target_port=None):
        target_port = target_port or self.target.getsockname()[1]
        self.proc = subprocess.Popen(
            [*BROKER, "--route", f"{self.port}=127.0.0.1:{target_port}",
             "--log-dir", self.tmp.name, *extra], stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
            text=True, encoding="utf-8", errors="replace",
            creationflags=subprocess.CREATE_NEW_PROCESS_GROUP if WINDOWS else 0)
        self.addCleanup(self.proc.stdout.close)
        self.addCleanup(self.proc.wait)
        self.addCleanup(self.proc.kill)
        for line in self.proc.stdout:
            if "Lausche" in line:
                return
        self.fail("Broker ist nicht gestartet")

    def connect(self):
        s = socket.create_connection(("127.0.0.1", self.port), timeout=10)
        self.addCleanup(s.close)
        return s

    def accept(self):
        self.target.settimeout(10)
        s, _ = self.target.accept()
        s.settimeout(10)
        self.addCleanup(s.close)
        return s

    def stop(self):
        self.proc.send_signal(signal.CTRL_BREAK_EVENT if WINDOWS else signal.SIGTERM)
        err = self.proc.stdout.read()
        self.assertEqual(self.proc.wait(10), 0)
        self.assertNotIn("Traceback", err)
        return [json.loads(line) for p in Path(self.tmp.name).glob("*.jsonl")
                for line in p.read_bytes().splitlines()]

    def test_keepalive_messages_are_separate_and_masked(self):
        self.start()
        c = self.connect()
        t = self.accept()
        req = "<Sale><PAN>4111111111111111</PAN><Text>Grüezi</Text></Sale>".encode()
        for i in range(3):
            c.sendall(req)
            self.assertEqual(t.recv(65536), req)  # Original kommt unmaskiert an
            t.sendall(b"<Ok n='%d'/>" % i)
            self.assertEqual(c.recv(65536), b"<Ok n='%d'/>" % i)
        records = self.stop()  # Verbindung noch offen: Abbruch darf nichts verlieren
        data = [r for r in records if "text" in r]
        self.assertEqual([r["direction"] for r in data], ["client->target", "target->client"] * 3)
        self.assertIn("411111******1111", data[0]["text"])
        self.assertIn("Grüezi", data[0]["text"])
        self.assertNotIn("4111111111111111", json.dumps(records))

    def test_large_binary_both_ways_with_half_close(self):
        self.start("--unmasked")
        blob, answer = os.urandom(5_000_000), os.urandom(3_000_000)
        c = self.connect()
        t = self.accept()
        sender = threading.Thread(target=lambda: (c.sendall(blob), c.shutdown(socket.SHUT_WR)))
        sender.start()
        self.assertEqual(read_all(t), blob)
        sender.join()
        sender = threading.Thread(target=lambda: (t.sendall(answer), t.close()))
        sender.start()
        self.assertEqual(read_all(c), answer)
        sender.join()
        time.sleep(0.2)
        import base64
        got = {"client->target": b"", "target->client": b""}
        for r in self.stop():
            if "base64" in r:
                got[r["direction"]] += base64.b64decode(r["base64"])
        self.assertEqual(got, {"client->target": blob, "target->client": answer})

    def test_split_message_is_one_record(self):
        self.start()
        c = self.connect()
        self.accept()
        c.sendall(b"<A><PAN>41111111")
        time.sleep(0.1)
        c.sendall(b"11111111</PAN></A>")
        time.sleep(0.1)
        data = [r for r in self.stop() if "text" in r]
        self.assertEqual([r["text"] for r in data], ["<A><PAN>411111******1111</PAN></A>"])

    def make_logs(self):
        def name(age):
            return f"posxml-{date.today() - timedelta(days=age)}.jsonl"
        keep = {name(0), name(29), name(30), "posxml-2020-01-01.jsonl.bak",
                "notizen.txt", "x-posxml-2020-01-01.jsonl"}
        old = {name(31), name(400)}
        for n in keep | old:
            Path(self.tmp.name, n).touch()
        return keep, old

    def logs_after_start(self, *extra):
        self.start(*extra)
        time.sleep(0.3)
        self.stop()
        return {p.name for p in Path(self.tmp.name).iterdir()}

    def test_old_logs_are_deleted(self):
        keep, _ = self.make_logs()
        self.assertEqual(self.logs_after_start(), keep)

    def test_keep_days_zero_keeps_everything(self):
        keep, old = self.make_logs()
        self.assertEqual(self.logs_after_start("--keep-days", "0"), keep | old)

    def test_target_down(self):
        self.start(target_port=free_port())
        c = self.connect()
        try:
            self.assertEqual(c.recv(10), b"")
        except ConnectionError:
            pass
        self.assertEqual([r["event"] for r in self.stop()], ["connect_failed"])

    def test_mask(self):
        cases = {
            "<CVV2>123</CVV2><x PIN='1234'/>": '<CVV2>***</CVV2><x PIN="***"/>',
            "<a:Track2 x='1'>99</a:Track2>": "<a:Track2 x='1'>***</a:Track2>",
            ";4111111111111111=30121010000?": ";411111******1111=***?",
            "4111 1111 1111 1111": "411111******1111",
            "2026-12-24 4111111111111111 12": "2026-12-24 411111******1111 12",
        }
        for harmless in ("<Id>1234567890123456</Id>", "<Track/><b>x</b>", "<PinPad>7</PinPad>",
                         "2026-12-24 10:15:00"):
            cases[harmless] = harmless
        self.start()
        for text in cases:
            c = self.connect()
            t = self.accept()
            c.sendall(text.encode())
            c.shutdown(socket.SHUT_WR)
            self.assertEqual(read_all(t), text.encode())
            t.close()
            self.assertEqual(read_all(c), b"")
        got = [r["text"] for r in self.stop() if "text" in r]
        self.assertCountEqual(got, cases.values())

    def test_declared_encoding(self):
        self.start()
        c = self.connect()
        self.accept()
        c.sendall('<?xml version="1.0" encoding="ISO-8859-1"?><A>Grüezi</A>'.encode("latin-1"))
        time.sleep(0.1)
        self.assertIn("Grüezi", [r["text"] for r in self.stop() if "text" in r][0])


ITEMS = (b"\t<Item>\n\t\t<Type>Revenue</Type>\n\t\t<TotalAmount>13.6</TotalAmount>%s\n"
         b"\t\t<Outlet>1</Outlet>\n\t\t<Text>Beilagensalat</Text>\n\t\t<Quantity>2</Quantity>\n"
         b"\t</Item>\n\t<Item>\n\t\t<Type>Payment</Type>\n\t\t<TotalAmount>13.6</TotalAmount>\n"
         b"\t\t<ResNo>12345</ResNo>\n\t</Item>\n")


def invoice(extra=b"", header=b"", path=b"/CloseInvoice"):
    body = b'<?xml version="1.0"?>\n<Body>\n' + ITEMS % extra + b"</Body>\n"
    return (b"POST " + path + b" HTTP/1.1\r\nHost: broker:9100\r\nOutlet: 1\r\n" + header +
            b"Content-Length: %d\r\n\r\n" % len(body) + body)


ORIGINAL = invoice()
CHANGED = invoice(b"\n\t\t<SingleAmount>6.80</SingleAmount>")


class SingleAmountTest(BrokerTest):  # erbt: auch mit Option bleibt sonst alles transparent
    def start(self, *extra, **kw):
        super().start("--single-amount", *extra, **kw)

    def exchange(self, *chunks, pause=0.0):
        c = self.connect()
        t = self.accept()
        for chunk in chunks:
            c.sendall(chunk)
            time.sleep(pause)
        c.shutdown(socket.SHUT_WR)
        got = read_all(t)
        t.close()
        read_all(c)
        return got

    def test_insert_and_record_both(self):
        self.start()
        self.assertEqual(self.exchange(ORIGINAL), CHANGED)
        data = [r for r in self.stop() if "text" in r]
        self.assertEqual([(r["direction"], r["text"]) for r in data],
                         [("client->target", ORIGINAL.decode()), ("broker->target", CHANGED.decode())])

    def test_keepalive_pipelined_and_split(self):
        self.start()
        find = b"POST /FindReservationByRoom HTTP/1.1\r\nContent-Length: 30\r\n\r\n" \
               b"<Body><Room>9000</Room></Body>"
        get = b"GET / HTTP/1.1\r\n\r\n"
        stream, expected = find + ORIGINAL + get + ORIGINAL, find + CHANGED + get + CHANGED
        self.assertEqual(self.exchange(stream), expected)
        self.assertEqual(self.exchange(*(stream[i:i + 7] for i in range(0, len(stream), 7)),
                                       pause=0.001), expected)

    def test_expect_100_continue(self):
        self.start()
        message = invoice(header=b"Expect: 100-continue\r\n")
        head, body = message.split(b"\r\n\r\n")
        c = self.connect()
        t = self.accept()
        c.sendall(head + b"\r\n\r\n")
        self.assertEqual(c.recv(1000), b"HTTP/1.1 100 Continue\r\n\r\n")
        c.sendall(body)
        c.shutdown(socket.SHUT_WR)
        self.assertEqual(read_all(t), CHANGED)

    def test_everything_else_unchanged(self):
        self.start()
        chunked = b"POST /CloseInvoice HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nhello\r\n0\r\n\r\n"
        for message in (invoice(path=b"/Other"), CHANGED, chunked, ORIGINAL[:-20],
                        ORIGINAL.split(b"\r\n\r\n")[1],
                        ORIGINAL.replace(b"<Quantity>2<", b"<Quantity>0<"),
                        ORIGINAL.replace(b"<Quantity>2<", b"<Quantity>x<")):
            self.assertEqual(self.exchange(message), message)

    def test_amounts(self):
        self.start()
        sent, expected = b"", b""
        for total, quantity, single in (("10.00", "3", "3.33"), ("0.05", "2", "0.03"),
                                        ("-13.6", "-2", "6.80"), ("-13.6", "2", "-6.80"),
                                        ("7", "0.35", "20.00"), ("0", "-1", "0.00"),
                                        ("-0.01", "3", "0.00")):
            item = f"<Item><TotalAmount>{total}</TotalAmount>%s<Quantity>{quantity}</Quantity></Item>"
            sent += (item % "").encode()
            expected += (item % f"<SingleAmount>{single}</SingleAmount>").encode()
        head = b"POST /CloseInvoice HTTP/1.1\r\nContent-Length: %d\r\n\r\n"
        self.assertEqual(self.exchange(head % len(sent) + sent), head % len(expected) + expected)


if __name__ == "__main__":
    unittest.main()
