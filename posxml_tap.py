#!/usr/bin/env python3
"""Transparenter Broker fuer POSXML: leitet Bytes unveraendert weiter und zeichnet sie auf.

Beispiel (Kasse -> Broker:9100 -> Terminal/Server 192.168.1.50:9100):

    python3 posxml_tap.py --route 0.0.0.0:9100=192.168.1.50:9100

Arbeitet auf TCP-Ebene und funktioniert daher mit XML ueber rohes TCP (egal welches
Framing) und mit HTTP. Nur Python-Standardbibliothek, ab Python 3.9.
"""
import argparse
import asyncio
import base64
import itertools
import json
import os
import queue
import re
import signal
import socket
import sys
import threading
import time
from datetime import date, datetime, timedelta
from decimal import ROUND_HALF_UP, Decimal
from pathlib import Path

CHUNK = 65536
MAX_RECORD = 4 * 1024 * 1024  # spaetestens dann wird ein Aufzeichnungsblock geschrieben

# --- Maskierung (betrifft nur die Aufzeichnung, nie die weitergeleiteten Daten) ---

SECRET = r"(?:CVV2?|CVC2?|Track[123]?(?:Data)?|PIN(?:Block)?)"
SECRET_ELEMENT = re.compile(
    rf"(<(?:[\w.-]+:)?({SECRET})(?:\s[^<>]*)?(?<!/)>)[^<]*(?=</)", re.I)
SECRET_ATTR = re.compile(rf"(\b{SECRET}\s*=\s*)(\"[^\"]*\"|'[^']*')", re.I)
TRACK2 = re.compile(r"(?<!\d)(\d{13,19})[=D]\d{4,}")
DIGIT_RUN = re.compile(r"\d(?:[ -]?\d)+")


def luhn_ok(digits):
    total = 0
    for i, c in enumerate(reversed(digits)):
        n = int(c) * (2 if i % 2 else 1)
        total += n - 9 if n > 9 else n
    return total % 10 == 0


def _mask_digits(digits):
    return digits[:6] + "*" * (len(digits) - 10) + digits[-4:]


def _mask_run(match):
    """Findet Kartennummern auch, wenn davor oder danach weitere Zahlengruppen stehen."""
    run = match.group()
    groups = list(re.finditer(r"\d+", run))
    out, pos, i = "", 0, 0
    while i < len(groups):
        digits, found = "", None
        for j in range(i, len(groups)):
            digits += groups[j].group()
            if len(digits) > 19:
                break
            if len(digits) >= 13 and luhn_ok(digits):
                found = j, digits
        if found:
            out += run[pos:groups[i].start()] + _mask_digits(found[1])
            i = found[0]
            pos = groups[i].end()
        i += 1
    return out + run[pos:]


def mask(text):
    text = SECRET_ELEMENT.sub(r"\1***", text)
    text = SECRET_ATTR.sub(r'\1"***"', text)
    text = TRACK2.sub(lambda m: _mask_digits(m[1]) + "=***", text)
    return DIGIT_RUN.sub(_mask_run, text)


def decode(data):
    if data[:2] in (b"\xff\xfe", b"\xfe\xff"):
        return data.decode("utf-16", "replace")
    declared = re.search(rb"<\?xml[^>]*encoding=[\"']([\w.-]+)", data[:2048])
    for encoding in ([declared[1].decode()] if declared else []) + ["utf-8"]:
        try:
            return data.decode(encoding)
        except (UnicodeDecodeError, LookupError):
            pass
    return data.decode("latin-1")


# --- Aufzeichnung ---

LOG_NAME = re.compile(r"posxml-(\d{4}-\d{2}-\d{2})\.jsonl")
CLEANUP_INTERVAL = 3600

def log(message):
    print(f"{datetime.now():%H:%M:%S} {message}", flush=True)


class Recorder:
    """Schreibt JSON-Zeilen in einem eigenen Thread, damit die Platte nie den Verkehr bremst."""

    def __init__(self, directory, unmasked=False, keep_days=0):
        self.directory = Path(directory)
        self.directory.mkdir(parents=True, exist_ok=True, mode=0o700)
        self.unmasked = unmasked
        self.keep_days = keep_days
        self.queue = queue.Queue()
        self.thread = threading.Thread(target=self._run, daemon=True)
        self.thread.start()

    def put(self, entry, data=None):
        self.queue.put((time.time(), entry, data))

    def close(self):
        self.queue.put(None)
        self.thread.join()

    def _run(self):
        next_cleanup = time.monotonic()
        while True:
            if time.monotonic() >= next_cleanup:
                self._cleanup()
                next_cleanup = time.monotonic() + CLEANUP_INTERVAL
            try:
                item = self.queue.get(timeout=max(0, next_cleanup - time.monotonic()))
            except queue.Empty:
                continue
            if item is None:
                return
            try:
                self._write(*item)
            except Exception as exc:  # Aufzeichnungsfehler duerfen den Verkehr nicht stoeren
                log(f"FEHLER beim Aufzeichnen: {exc!r}")

    def _cleanup(self):
        """Loescht eigene Tagesdateien, deren Datum mehr als keep_days Tage zurueckliegt."""
        if not self.keep_days:
            return
        try:
            oldest = (date.today() - timedelta(days=self.keep_days)).isoformat()
            for path in self.directory.iterdir():
                match = LOG_NAME.fullmatch(path.name)
                if match and match[1] < oldest and path.is_file():
                    try:
                        path.unlink()
                        log(f"Alte Aufzeichnung geloescht: {path.name}")
                    except OSError as exc:  # z. B. noch geoeffnet: naechster Versuch folgt
                        log(f"FEHLER beim Loeschen von {path.name}: {exc!r}")
        except Exception as exc:
            log(f"FEHLER beim Aufraeumen: {exc!r}")

    def _write(self, now, entry, data):
        when = datetime.fromtimestamp(entry.pop("time", now)).astimezone()
        record = {"time": when.isoformat(timespec="milliseconds"), **entry}
        if data is not None:
            text = decode(data)
            record["bytes"] = len(data)
            record["text"] = text if self.unmasked else mask(text)
            if self.unmasked:
                record["base64"] = base64.b64encode(data).decode()
        path = self.directory / f"posxml-{when:%Y-%m-%d}.jsonl"
        fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_APPEND, 0o600)
        with open(fd, "w", encoding="utf-8") as f:
            f.write(json.dumps(record, ensure_ascii=False) + "\n")


class Stream:
    """Fasst die TCP-Stuecke einer Richtung zu lesbaren Nachrichten zusammen.

    Das Protokoll wird nicht interpretiert. Eine Nachricht gilt als fertig, wenn die
    Gegenseite antwortet, die Leitung kurz still ist oder die Verbindung endet.
    """

    def __init__(self, recorder, meta, idle):
        self.recorder, self.meta, self.idle = recorder, meta, idle
        self.buffer = bytearray()
        self.started = 0.0
        self.timer = None

    def feed(self, data):
        if not self.buffer:
            self.started = time.time()
        self.buffer += data
        if self.timer:
            self.timer.cancel()
        self.timer = asyncio.get_running_loop().call_later(self.idle, self.flush)
        if len(self.buffer) >= MAX_RECORD:
            self.flush()

    def other_side_spoke(self):
        if self.buffer and self.buffer[-64:].rstrip(b"\r\n\t \0\x03\x04").endswith(b">"):
            self.flush()

    def flush(self):
        if self.timer:
            self.timer.cancel()
            self.timer = None
        if self.buffer:
            self.recorder.put({"time": self.started, **self.meta}, bytes(self.buffer))
            self.buffer.clear()


# --- Optional: SingleAmount live in CloseInvoice einfuegen (--single-amount) ---

MAX_HEAD = 64 * 1024
MAX_BODY = 8 * 1024 * 1024
ITEM = re.compile(rb"<Item(?:\s[^<>]*)?>.*?</Item>", re.S)
TOTAL = re.compile(rb"(\s*)<TotalAmount>\s*(-?\d+(?:\.\d+)?)\s*</TotalAmount>")
QUANTITY = re.compile(rb"<Quantity>\s*(-?\d+(?:\.\d+)?)\s*</Quantity>")


def _extend_item(match):
    item = match.group()
    totals, quantities = list(TOTAL.finditer(item)), QUANTITY.findall(item)
    if len(totals) != 1 or len(quantities) != 1 or b"<SingleAmount" in item:
        return item
    total, quantity = Decimal(totals[0][2].decode()), Decimal(quantities[0].decode())
    if not quantity:
        return item
    single = (total / quantity).quantize(Decimal("0.01"), ROUND_HALF_UP) + 0
    end = totals[0].end()
    return b"%s%s<SingleAmount>%s</SingleAmount>%s" % (
        item[:end], totals[0][1], str(single).encode(), item[end:])


def add_single_amount(body):
    return ITEM.sub(_extend_item, body)


class InvoiceRewriter:
    """Liest den HTTP-Anfragestrom mit und ergaenzt SingleAmount in POST .../CloseInvoice.

    Alles andere geht unveraendert durch. Was nicht sicher verstanden wird (kein HTTP,
    chunked, Fehler), schaltet die Verbindung dauerhaft auf reines Durchreichen.
    """

    def __init__(self, on_change, send_continue):
        self.on_change, self.send_continue = on_change, send_continue
        self.held = bytearray()
        self.skip = 0  # Restbytes eines Bodys, der unveraendert durchgeht
        self.continued = False
        self.raw = False

    def feed(self, data):
        if self.raw:
            return data
        self.held += data
        out = bytearray()
        try:
            while self.held and not self.raw and self._step(out):
                pass
        except Exception as exc:
            self._give_up(repr(exc))
        if self.raw:
            out += self.finish()
        return bytes(out)

    def finish(self):
        rest = bytes(self.held)
        self.held.clear()
        return rest

    def _give_up(self, reason):
        log(f"SingleAmount: Verbindung wird unveraendert durchgereicht ({reason})")
        self.raw = True

    def _pass(self, out, count):
        out += self.held[:count]
        del self.held[:count]
        return True

    def _step(self, out):
        """Verarbeitet das Naechste aus dem Puffer; False = es fehlen noch Daten."""
        if self.skip:
            count = min(self.skip, len(self.held))
            self.skip -= count
            return self._pass(out, count)
        if not re.match(rb"[A-Z]{1,16}(?: |$)", self.held[:17]):
            return self._give_up("kein HTTP")
        end = self.held.find(b"\r\n\r\n")
        if end < 0:
            return self._give_up("HTTP-Kopf zu gross") if len(self.held) > MAX_HEAD else False
        head = bytes(self.held[:end + 4])
        request, *lines = head[:-4].split(b"\r\n")
        parts = request.split(b" ")
        if len(parts) != 3 or not parts[2].startswith(b"HTTP/1."):
            return self._give_up("kein HTTP/1.x")
        headers = [(n.strip().lower(), v.strip()) for n, _, v in (x.partition(b":") for x in lines)]
        names = [n for n, _ in headers]
        fields = dict(headers)
        length = fields.get(b"content-length", b"0")
        if (b"transfer-encoding" in names or names.count(b"content-length") > 1
                or not re.fullmatch(rb"\d{1,15}", length)):
            return self._give_up("Body-Laenge nicht eindeutig")
        length = int(length)
        path = parts[1].partition(b"?")[0].lower()
        if (parts[0] != b"POST" or not path.endswith(b"/closeinvoice")
                or b"content-encoding" in names or length > MAX_BODY):
            self.skip = length
            return self._pass(out, len(head))

        if len(self.held) < len(head) + length:
            if fields.get(b"expect", b"").lower() == b"100-continue" and not self.continued:
                # Die Kasse wartet auf Freigabe, der Kopf wird aber noch zurueckgehalten.
                self.continued = True
                self.send_continue()
            return False
        body = bytes(self.held[len(head):len(head) + length])
        new_body = add_single_amount(body)
        new_head = head
        if new_body != body:
            new_head = re.sub(rb"(?im)^(content-length[ \t]*:[ \t]*)\d+",
                              lambda m: m[1] + str(len(new_body)).encode(), new_head)
        if self.continued:  # bereits beantwortet, sonst kaeme ein zweites "100 Continue"
            new_head = re.sub(rb"(?im)^expect[ \t]*:[^\r\n]*\r\n", b"", new_head)
        self.continued = False
        del self.held[:len(head) + length]
        out += new_head + new_body
        if new_body != body:
            self.on_change(new_head + new_body)
        return True


# --- Weiterleitung ---

async def pump(reader, writer, own, other, rewriter=None):
    while data := await reader.read(CHUNK):
        other.other_side_spoke()
        own.feed(data)
        if rewriter:
            data = rewriter.feed(data)
        if data:
            writer.write(data)
            await writer.drain()
    if rewriter and (rest := rewriter.finish()):
        writer.write(rest)
    if writer.can_write_eof():
        writer.write_eof()  # Half-Close weiterreichen, Gegenrichtung bleibt offen


connection_ids = itertools.count(1)


async def handle(client_r, client_w, target, recorder, idle, single_amount=False):
    conn = f"{datetime.now():%H%M%S}-{next(connection_ids)}"
    peer = "%s:%s" % client_w.get_extra_info("peername")[:2]
    base = {"conn": conn, "client": peer, "target": "%s:%s" % target}

    def event(name, **extra):
        log(f"[{conn}] {name} {peer} -> {base['target']} {extra.get('error', '')}".rstrip())
        recorder.put({**base, "event": name, **extra})

    try:
        server_r, server_w = await asyncio.wait_for(asyncio.open_connection(*target), 10)
    except (OSError, asyncio.TimeoutError) as exc:
        event("connect_failed", error=repr(exc))
        client_w.transport.abort()
        return

    for writer in (client_w, server_w):
        writer.get_extra_info("socket").setsockopt(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)
    event("open")
    request = Stream(recorder, {**base, "direction": "client->target"}, idle)
    response = Stream(recorder, {**base, "direction": "target->client"}, idle)
    rewriter = None
    if single_amount:
        def on_change(message):
            request.flush()  # erst das Original, dann die geaenderte Fassung aufzeichnen
            recorder.put({**base, "direction": "broker->target"}, message)
        rewriter = InvoiceRewriter(
            on_change, lambda: client_w.write(b"HTTP/1.1 100 Continue\r\n\r\n"))
    pumps = [asyncio.ensure_future(pump(client_r, server_w, request, response, rewriter)),
             asyncio.ensure_future(pump(server_r, client_w, response, request))]
    error = {}
    try:
        await asyncio.gather(*pumps)
    except OSError as exc:
        error = {"error": repr(exc)}
        client_w.transport.abort()
        server_w.transport.abort()
    finally:
        for task in pumps:
            task.cancel()
        for stream in sorted((request, response), key=lambda s: s.started):
            stream.flush()
        client_w.close()
        server_w.close()
        event("close", **error)


def parse_route(value):
    try:
        listen, target = value.split("=")
        bind, _, port = listen.rpartition(":")
        host, _, target_port = target.rpartition(":")
        if not host:
            raise ValueError
        return (bind.strip("[]") or "127.0.0.1", int(port)), (host.strip("[]"), int(target_port))
    except ValueError:
        raise argparse.ArgumentTypeError(f"{value!r}: erwartet [BIND:]PORT=ZIELHOST:ZIELPORT")


def parse_days(value):
    if not re.fullmatch(r"[0-9]{1,5}", value):
        raise argparse.ArgumentTypeError(f"{value!r}: erwartet 0 bis 99999 Tage")
    return int(value)


async def serve(args, recorder):
    stop = asyncio.Event()
    loop = asyncio.get_running_loop()
    for sig in (signal.SIGINT, getattr(signal, "SIGBREAK", signal.SIGTERM)):
        try:
            loop.add_signal_handler(sig, stop.set)
        except NotImplementedError:  # Windows (Strg+C, Strg+Pause)
            signal.signal(sig, lambda *_: loop.call_soon_threadsafe(stop.set))
    servers = []
    for (bind, port), target in args.route:
        def accept(r, w, target=target):
            return handle(r, w, target, recorder, args.idle, args.single_amount)
        servers.append(await asyncio.start_server(accept, bind, port))
        log(f"Lausche auf {bind}:{port} -> {target[0]}:{target[1]}")
    await stop.wait()
    log("Beende ...")
    for server in servers:
        server.close()


def main():
    parser = argparse.ArgumentParser(description="Transparenter, aufzeichnender POSXML-Broker")
    parser.add_argument("--route", action="append", type=parse_route, required=True,
                        metavar="[BIND:]PORT=HOST:PORT",
                        help="Lauschadresse und Ziel, mehrfach moeglich (BIND-Standard: 127.0.0.1)")
    parser.add_argument("--log-dir", default="recordings", help="Standard: recordings")
    parser.add_argument("--keep-days", type=parse_days, default=30, metavar="TAGE",
                        help="Aeltere Aufzeichnungen loeschen (Standard: 30, 0 = nie loeschen)")
    parser.add_argument("--idle", type=float, default=0.5, metavar="SEK",
                        help="Stille, nach der eine Nachricht als fertig gilt (Standard: 0.5)")
    parser.add_argument("--single-amount", action="store_true",
                        help="SingleAmount (= TotalAmount / Quantity) live in CloseInvoice einfuegen")
    parser.add_argument("--unmasked", action="store_true",
                        help="Kartendaten NICHT maskieren und Rohbytes als base64 mitschreiben "
                             "(nur mit Testkarten verwenden!)")
    args = parser.parse_args()
    recorder = Recorder(args.log_dir, args.unmasked, args.keep_days)
    try:
        asyncio.run(serve(args, recorder))
    except KeyboardInterrupt:
        pass
    except OSError as exc:
        sys.exit(f"Start fehlgeschlagen: {exc}")
    finally:
        recorder.close()


if __name__ == "__main__":
    main()
