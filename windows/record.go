package main

import (
	"bytes"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unicode/utf8"
)

const maxRecord = 4 * 1024 * 1024 // spätestens dann wird ein Block geschrieben

type record struct {
	Time      string `json:"time"`
	Conn      string `json:"conn"`
	Client    string `json:"client"`
	Target    string `json:"target"`
	Event     string `json:"event,omitempty"`
	Error     string `json:"error,omitempty"`
	Direction string `json:"direction,omitempty"`
	Bytes     int    `json:"bytes,omitempty"`
	Text      string `json:"text,omitempty"`
	Base64    string `json:"base64,omitempty"`
}

type item struct {
	when time.Time
	rec  record
	data []byte
}

// recorder schreibt in einer eigenen Goroutine, damit die Platte nie den Verkehr bremst.
type recorder struct {
	dir      string
	unmasked bool
	mu       sync.Mutex
	cond     *sync.Cond
	queue    []item
	closed   bool
	done     chan struct{}
}

func newRecorder(dir string, unmasked bool) (*recorder, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	r := &recorder{dir: dir, unmasked: unmasked, done: make(chan struct{})}
	r.cond = sync.NewCond(&r.mu)
	go r.run()
	return r, nil
}

var logName = regexp.MustCompile(`^(?:posxml-(\d{4}-\d{2}-\d{2})\.jsonl|service-(\d{4}-\d{2}-\d{2})\.log)$`)

// cleanup löscht sofort und danach stündlich eigene Tagesdateien, deren Datum mehr als
// keepDays Tage zurückliegt.
func (r *recorder) cleanup(keepDays int) {
	for ; ; time.Sleep(time.Hour) {
		oldest := time.Now().AddDate(0, 0, -keepDays).Format("2006-01-02")
		entries, err := os.ReadDir(r.dir)
		if err != nil {
			log.Printf("FEHLER beim Aufräumen: %v", err)
		}
		for _, e := range entries {
			m := logName.FindStringSubmatch(e.Name())
			if m == nil || m[1]+m[2] >= oldest || !e.Type().IsRegular() {
				continue
			}
			if err := os.Remove(filepath.Join(r.dir, e.Name())); err != nil {
				log.Printf("FEHLER beim Löschen: %v", err) // z. B. noch geöffnet: nächster Versuch folgt
			} else {
				log.Printf("Alte Aufzeichnung gelöscht: %s", e.Name())
			}
		}
	}
}

func (r *recorder) put(when time.Time, rec record, data []byte) {
	r.mu.Lock()
	r.queue = append(r.queue, item{when, rec, data})
	r.mu.Unlock()
	r.cond.Signal()
}

func (r *recorder) close() {
	r.mu.Lock()
	r.closed = true
	r.mu.Unlock()
	r.cond.Signal()
	<-r.done
}

func (r *recorder) run() {
	defer close(r.done)
	for {
		r.mu.Lock()
		for len(r.queue) == 0 && !r.closed {
			r.cond.Wait()
		}
		items := r.queue
		r.queue = nil
		r.mu.Unlock()
		if len(items) == 0 {
			return
		}
		for _, it := range items {
			if err := r.write(it); err != nil {
				log.Printf("FEHLER beim Aufzeichnen: %v", err)
			}
		}
	}
}

func (r *recorder) write(it item) error {
	rec := it.rec
	rec.Time = it.when.Format("2006-01-02T15:04:05.000-07:00")
	if it.data != nil {
		rec.Bytes = len(it.data)
		rec.Text = decode(it.data)
		if r.unmasked {
			rec.Base64 = base64.StdEncoding.EncodeToString(it.data)
		} else {
			rec.Text = mask(rec.Text)
		}
	}
	var line bytes.Buffer
	enc := json.NewEncoder(&line)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(rec); err != nil {
		return err
	}
	name := filepath.Join(r.dir, "posxml-"+it.when.Format("2006-01-02")+".jsonl")
	f, err := os.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(line.Bytes())
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// --- Nachrichten zusammenfassen ---

const (
	toTarget = 0
	toClient = 1
)

type stream struct {
	meta    record
	buf     []byte
	started time.Time
	gen     int // macht abgelaufene Timer früherer Daten unwirksam
}

// conversation fasst TCP-Stücke zu lesbaren Nachrichten zusammen, ohne das Protokoll zu
// interpretieren: fertig bei Antwort der Gegenseite, kurzer Stille oder Verbindungsende.
type conversation struct {
	mu      sync.Mutex
	rec     *recorder
	idle    time.Duration
	streams [2]stream
}

func newConversation(rec *recorder, base record, idle time.Duration) *conversation {
	c := &conversation{rec: rec, idle: idle}
	for i, direction := range []string{"client->target", "target->client"} {
		c.streams[i].meta = base
		c.streams[i].meta.Direction = direction
	}
	return c
}

func (c *conversation) feed(dir int, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	other := &c.streams[1-dir]
	if bytes.HasSuffix(bytes.TrimRight(other.buf, "\r\n\t \x00\x03\x04"), []byte(">")) {
		c.flush(other)
	}
	s := &c.streams[dir]
	if len(s.buf) == 0 {
		s.started = time.Now()
	}
	s.buf = append(s.buf, data...)
	s.gen++
	if len(s.buf) >= maxRecord {
		c.flush(s)
		return
	}
	gen := s.gen
	time.AfterFunc(c.idle, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		if s.gen == gen {
			c.flush(s)
		}
	})
}

func (c *conversation) flush(s *stream) {
	if len(s.buf) > 0 {
		c.rec.put(s.started, s.meta, s.buf)
		s.buf = nil
	}
}

// changed zeichnet eine geänderte Nachricht direkt nach ihrem Original auf.
func (c *conversation) changed(message []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	request := &c.streams[toTarget]
	c.flush(request)
	meta := request.meta
	meta.Direction = "broker->target"
	c.rec.put(time.Now(), meta, message)
}

func (c *conversation) finish() {
	c.mu.Lock()
	defer c.mu.Unlock()
	first, second := &c.streams[0], &c.streams[1]
	if second.started.Before(first.started) {
		first, second = second, first
	}
	c.flush(first)
	c.flush(second)
}

// --- Zeichensatz ---

var declaredEncoding = regexp.MustCompile(`<\?xml[^>]*encoding=["']([\w.-]+)`)

var cp1252 = []rune("€\u0081‚ƒ„…†‡ˆ‰Š‹Œ\u008dŽ\u008f\u0090‘’“”•–—˜™š›œ\u009džŸ")

func decode(data []byte) string {
	if bytes.HasPrefix(data, []byte{0xff, 0xfe}) || bytes.HasPrefix(data, []byte{0xfe, 0xff}) {
		var order binary.ByteOrder = binary.LittleEndian
		if data[0] == 0xfe {
			order = binary.BigEndian
		}
		var units []uint16
		for i := 2; i+1 < len(data); i += 2 {
			units = append(units, order.Uint16(data[i:]))
		}
		return string(utf16.Decode(units))
	}
	name := ""
	if m := declaredEncoding.FindSubmatch(data[:min(len(data), 2048)]); m != nil {
		name = strings.ToLower(string(m[1]))
	}
	single := strings.HasPrefix(name, "iso-8859") || name == "windows-1252"
	if !single && utf8.Valid(data) {
		return string(data)
	}
	out := make([]rune, len(data))
	for i, b := range data {
		out[i] = rune(b)
		if name == "windows-1252" && b >= 0x80 && b <= 0x9f {
			out[i] = cp1252[b-0x80]
		} else if name == "iso-8859-15" && b == 0xa4 {
			out[i] = '€'
		}
	}
	return string(out)
}

// --- Maskierung (betrifft nur die Aufzeichnung, nie die weitergeleiteten Daten) ---

const secret = `(?:CVV2?|CVC2?|Track[123]?(?:Data)?|PIN(?:Block)?)`

var (
	secretElement = regexp.MustCompile(`(?i)(<(?:[\w.-]+:)?` + secret + `(?:\s[^<>]*)?>)[^<]*</`)
	secretAttr    = regexp.MustCompile(`(?i)(\b` + secret + `\s*=\s*)(?:"[^"]*"|'[^']*')`)
	track2        = regexp.MustCompile(`(\d+)[=D]\d{4,}`)
	digitRun      = regexp.MustCompile(`\d(?:[ -]?\d)+`)
	digitGroup    = regexp.MustCompile(`\d+`)
)

func mask(text string) string {
	text = secretElement.ReplaceAllStringFunc(text, func(m string) string {
		tag := m[:strings.IndexByte(m, '>')+1]
		if strings.HasSuffix(tag, "/>") {
			return m
		}
		return tag + "***</"
	})
	text = secretAttr.ReplaceAllString(text, `${1}"***"`)
	text = track2.ReplaceAllStringFunc(text, func(m string) string {
		pan := m[:strings.IndexAny(m, "=D")]
		if len(pan) < 13 || len(pan) > 19 {
			return m
		}
		return maskDigits(pan) + "=***"
	})
	return digitRun.ReplaceAllStringFunc(text, maskRun)
}

// maskRun sucht in durch Leerzeichen/Bindestrich getrennten Zifferngruppen nach
// Kartennummern, auch wenn davor oder danach weitere Zahlen stehen.
func maskRun(run string) string {
	groups := digitGroup.FindAllStringIndex(run, -1)
	var out strings.Builder
	pos := 0
	for i := 0; i < len(groups); i++ {
		digits, end := "", -1
		pan := ""
		for j := i; j < len(groups); j++ {
			digits += run[groups[j][0]:groups[j][1]]
			if len(digits) > 19 {
				break
			}
			if len(digits) >= 13 && luhnOK(digits) {
				end, pan = j, digits
			}
		}
		if end >= 0 {
			out.WriteString(run[pos:groups[i][0]])
			out.WriteString(maskDigits(pan))
			pos = groups[end][1]
			i = end
		}
	}
	return out.String() + run[pos:]
}

func maskDigits(d string) string {
	return d[:6] + strings.Repeat("*", len(d)-10) + d[len(d)-4:]
}

func luhnOK(digits string) bool {
	total := 0
	for i := range len(digits) {
		n := int(digits[len(digits)-1-i] - '0')
		if i%2 == 1 {
			if n *= 2; n > 9 {
				n -= 9
			}
		}
		total += n
	}
	return total%10 == 0
}
