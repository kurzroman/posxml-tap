// Transparenter Broker für POSXML: leitet Bytes unverändert weiter und zeichnet sie auf.
//
// Bauen:  GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -o posxml-tap.exe .
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
)

type route struct{ listen, target string }
type routes []route

func (r *routes) String() string { return "" }

func (r *routes) Set(value string) error {
	bad := errors.New("erwartet [BIND:]PORT=ZIELHOST:ZIELPORT")
	listen, target, ok := strings.Cut(value, "=")
	if !ok {
		return bad
	}
	if !strings.Contains(listen, ":") {
		listen = "127.0.0.1:" + listen
	}
	for _, addr := range []string{listen, target} {
		host, port, err := net.SplitHostPort(addr)
		if err != nil || host == "" {
			return bad
		}
		if _, err := net.LookupPort("tcp", port); err != nil {
			return bad
		}
	}
	*r = append(*r, route{listen, target})
	return nil
}

type broker struct {
	rec    *recorder
	idle   time.Duration
	single bool // SingleAmount live einfügen
	nextID atomic.Int64
	wg     sync.WaitGroup
}

func (b *broker) handle(ctx context.Context, client *net.TCPConn, target string) {
	defer client.Close()
	base := record{
		Conn:   fmt.Sprintf("%s-%d", time.Now().Format("150405"), b.nextID.Add(1)),
		Client: client.RemoteAddr().String(),
		Target: target,
	}
	event := func(name string, err error) {
		r := base
		r.Event = name
		if err != nil {
			r.Error = err.Error()
		}
		log.Printf("[%s] %s %s -> %s %s", r.Conn, name, r.Client, target, r.Error)
		b.rec.put(time.Now(), r, nil)
	}

	dialer := net.Dialer{Timeout: 10 * time.Second}
	conn, err := dialer.DialContext(ctx, "tcp", target)
	if err != nil {
		event("connect_failed", err)
		client.SetLinger(0)
		return
	}
	server := conn.(*net.TCPConn)
	defer server.Close()
	event("open", nil)

	// Beim Beenden des Brokers offene Verbindungen schliessen.
	defer context.AfterFunc(ctx, func() { client.Close(); server.Close() })()

	c := newConversation(b.rec, base, b.idle)
	var rw *invoiceRewriter
	if b.single {
		rw = &invoiceRewriter{
			onChange:     c.changed,
			sendContinue: func() { io.WriteString(client, "HTTP/1.1 100 Continue\r\n\r\n") },
		}
	}
	results := make(chan error, 2)
	go func() { results <- pump(client, server, c, toTarget, rw) }()
	go func() { results <- pump(server, client, c, toClient, nil) }()
	var failure error
	for range 2 {
		if err := <-results; err != nil && failure == nil {
			failure = err
			client.SetLinger(0) // Abbruch als Abbruch weiterreichen
			server.SetLinger(0)
			client.Close()
			server.Close()
		}
	}
	c.finish()
	if ctx.Err() != nil {
		failure = errors.New("Broker beendet")
	}
	event("close", failure)
}

func pump(src, dst *net.TCPConn, c *conversation, dir int, rw *invoiceRewriter) error {
	buf := make([]byte, 64*1024)
	for {
		n, err := src.Read(buf)
		if n > 0 {
			// Nur eine Kopie im Speicher. Vor dem Senden, damit die Antwort nie
			// vor ihrer Anfrage in der Aufzeichnung steht.
			c.feed(dir, buf[:n])
			data := buf[:n]
			if rw != nil {
				data = rw.feed(data)
			}
			if len(data) > 0 {
				if _, werr := dst.Write(data); werr != nil {
					return werr
				}
			}
		}
		if err == io.EOF {
			if rw != nil {
				if rest := rw.finish(); len(rest) > 0 {
					if _, werr := dst.Write(rest); werr != nil {
						return werr
					}
				}
			}
			return dst.CloseWrite() // Half-Close: Gegenrichtung bleibt offen
		}
		if err != nil {
			return err
		}
	}
}

type config struct {
	routes   routes
	dir      string
	keepDays uint
	idle     float64
	single   bool
	unmasked bool
}

func parseConfig(args []string) config {
	var c config
	fs := flag.NewFlagSet("posxml-tap", flag.ExitOnError)
	fs.Var(&c.routes, "route", "[BIND:]PORT=HOST:PORT, mehrfach möglich (BIND-Standard: 127.0.0.1)")
	fs.StringVar(&c.dir, "log-dir", "", "Ordner für die Aufzeichnungen (Standard: recordings)")
	fs.UintVar(&c.keepDays, "keep-days", 30, "Aufzeichnungen nach so vielen Tagen löschen (0 = nie)")
	fs.Float64Var(&c.idle, "idle", 0.5, "Sekunden Stille, nach denen eine Nachricht als fertig gilt")
	fs.BoolVar(&c.single, "single-amount", false,
		"SingleAmount (= TotalAmount / Quantity) live in CloseInvoice einfügen")
	fs.BoolVar(&c.unmasked, "unmasked", false,
		"Kartendaten NICHT maskieren und Rohbytes als base64 mitschreiben (nur mit Testkarten!)")
	fs.Usage = func() {
		fmt.Fprint(fs.Output(), `Aufruf:
  posxml-tap --route 0.0.0.0:9100=192.168.1.50:9100 [Optionen]
  posxml-tap service install --route ... [Optionen]   Windows-Dienst einrichten und starten
  posxml-tap service uninstall                        Windows-Dienst beenden und entfernen

Optionen:
`)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	if len(c.routes) == 0 || fs.NArg() > 0 || c.keepDays > 99999 {
		fs.Usage()
		os.Exit(2)
	}
	return c
}

func main() {
	log.SetFlags(log.Ltime)
	if len(os.Args) > 1 && os.Args[1] == "service" {
		if err := serviceCommand(os.Args[2:]); err != nil {
			log.Fatalf("FEHLER: %v", err)
		}
		return
	}
	c := parseConfig(os.Args[1:])
	if c.dir == "" {
		c.dir = "recordings"
	}
	// Unter Windows deckt SIGTERM auch das Schliessen des Konsolenfensters ab.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, c, func() {}); err != nil {
		log.Fatalf("Start fehlgeschlagen: %v", err)
	}
}

// run arbeitet, bis ctx endet. ready wird aufgerufen, sobald alle Ports offen sind.
func run(ctx context.Context, c config, ready func()) error {
	var listeners []net.Listener
	closeAll := func() {
		for _, l := range listeners {
			l.Close()
		}
	}
	for _, r := range c.routes {
		l, err := net.Listen("tcp", r.listen)
		if err != nil {
			closeAll()
			return err
		}
		listeners = append(listeners, l)
	}
	rec, err := newRecorder(c.dir, c.unmasked)
	if err != nil {
		closeAll()
		return err
	}
	if c.keepDays > 0 {
		go rec.cleanup(int(c.keepDays))
	}
	b := &broker{rec: rec, idle: time.Duration(c.idle * float64(time.Second)), single: c.single}
	for i, l := range listeners {
		target := c.routes[i].target
		b.wg.Add(1)
		go func() {
			defer b.wg.Done()
			for {
				conn, err := l.Accept()
				if errors.Is(err, net.ErrClosed) {
					return
				}
				if err != nil {
					log.Printf("Annahme fehlgeschlagen: %v", err)
					time.Sleep(100 * time.Millisecond)
					continue
				}
				b.wg.Add(1)
				go func() {
					defer b.wg.Done()
					b.handle(ctx, conn.(*net.TCPConn), target)
				}()
			}
		}()
		log.Printf("Lausche auf %s -> %s", c.routes[i].listen, target)
	}

	ready()
	<-ctx.Done()
	log.Print("Beende ...")
	closeAll()
	b.wg.Wait()
	rec.close()
	return nil
}
