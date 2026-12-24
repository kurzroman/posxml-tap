package main

import (
	"bytes"
	"log"
	"math/big"
	"regexp"
	"strconv"
)

const (
	maxHead = 64 * 1024
	maxBody = 8 * 1024 * 1024
)

var (
	itemRe     = regexp.MustCompile(`(?s)<Item(?:\s[^<>]*)?>.*?</Item>`)
	totalRe    = regexp.MustCompile(`(\s*)<TotalAmount>\s*(-?\d+(?:\.\d+)?)\s*</TotalAmount>`)
	quantityRe = regexp.MustCompile(`<Quantity>\s*(-?\d+(?:\.\d+)?)\s*</Quantity>`)
	methodRe   = regexp.MustCompile(`^[A-Z]{1,16}(?: |$)`)
	lengthRe   = regexp.MustCompile(`^\d{1,15}$`)
	lengthHdr  = regexp.MustCompile(`(?im)^(content-length[ \t]*:[ \t]*)\d+`)
	expectHdr  = regexp.MustCompile(`(?im)^expect[ \t]*:[^\r\n]*\r\n`)
	headEnd    = []byte("\r\n\r\n")
)

// addSingleAmount ergänzt SingleAmount = TotalAmount / Quantity in jedem Item mit beiden Feldern.
func addSingleAmount(body []byte) []byte {
	return itemRe.ReplaceAllFunc(body, func(item []byte) []byte {
		totals := totalRe.FindAllSubmatchIndex(item, -1)
		quantities := quantityRe.FindAllSubmatch(item, -1)
		if len(totals) != 1 || len(quantities) != 1 || bytes.Contains(item, []byte("<SingleAmount")) {
			return item
		}
		m := totals[0]
		total, ok1 := new(big.Rat).SetString(string(item[m[4]:m[5]]))
		quantity, ok2 := new(big.Rat).SetString(string(quantities[0][1]))
		if !ok1 || !ok2 || quantity.Sign() == 0 {
			return item
		}
		single := total.Quo(total, quantity).FloatString(2) // rundet kaufmännisch
		if single == "-0.00" {
			single = "0.00"
		}
		return bytes.Join([][]byte{
			item[:m[1]], item[m[2]:m[3]],
			[]byte("<SingleAmount>" + single + "</SingleAmount>"), item[m[1]:],
		}, nil)
	})
}

// invoiceRewriter liest den HTTP-Anfragestrom mit und ergänzt SingleAmount in POST .../CloseInvoice.
//
// Alles andere geht unverändert durch. Was nicht sicher verstanden wird (kein HTTP, chunked),
// schaltet die Verbindung dauerhaft auf reines Durchreichen.
type invoiceRewriter struct {
	onChange     func([]byte)
	sendContinue func()
	held         []byte
	skip         int // Restbytes eines Bodys, der unverändert durchgeht
	continued    bool
	raw          bool
}

func (r *invoiceRewriter) feed(data []byte) []byte {
	if r.raw {
		return data
	}
	r.held = append(r.held, data...)
	var out []byte
	for len(r.held) > 0 && !r.raw && r.step(&out) {
	}
	if r.raw {
		out = append(out, r.finish()...)
	}
	return out
}

func (r *invoiceRewriter) finish() []byte {
	rest := r.held
	r.held = nil
	return rest
}

func (r *invoiceRewriter) giveUp(reason string) bool {
	log.Printf("SingleAmount: Verbindung wird unverändert durchgereicht (%s)", reason)
	r.raw = true
	return false
}

func (r *invoiceRewriter) pass(out *[]byte, count int) bool {
	*out = append(*out, r.held[:count]...)
	r.held = r.held[count:]
	return true
}

// step verarbeitet das Nächste aus dem Puffer; false = es fehlen noch Daten.
func (r *invoiceRewriter) step(out *[]byte) bool {
	if r.skip > 0 {
		count := min(r.skip, len(r.held))
		r.skip -= count
		return r.pass(out, count)
	}
	if !methodRe.Match(r.held[:min(17, len(r.held))]) {
		return r.giveUp("kein HTTP")
	}
	end := bytes.Index(r.held, headEnd)
	if end < 0 {
		if len(r.held) > maxHead {
			return r.giveUp("HTTP-Kopf zu gross")
		}
		return false
	}
	size := end + len(headEnd)
	head := r.held[:size]
	lines := bytes.Split(head[:end], []byte("\r\n"))
	request := bytes.Split(lines[0], []byte(" "))
	if len(request) != 3 || !bytes.HasPrefix(request[2], []byte("HTTP/1.")) {
		return r.giveUp("kein HTTP/1.x")
	}
	fields := map[string][]string{}
	for _, line := range lines[1:] {
		name, value, _ := bytes.Cut(line, []byte(":"))
		key := string(bytes.ToLower(bytes.TrimSpace(name)))
		fields[key] = append(fields[key], string(bytes.TrimSpace(value)))
	}
	length := 0
	if lengths := fields["content-length"]; len(lengths) > 1 || fields["transfer-encoding"] != nil ||
		len(lengths) == 1 && !lengthRe.MatchString(lengths[0]) {
		return r.giveUp("Body-Länge nicht eindeutig")
	} else if len(lengths) == 1 {
		n, err := strconv.Atoi(lengths[0])
		if err != nil {
			return r.giveUp("Body zu gross")
		}
		length = n
	}
	path, _, _ := bytes.Cut(request[1], []byte("?"))
	if string(request[0]) != "POST" || !bytes.HasSuffix(bytes.ToLower(path), []byte("/closeinvoice")) ||
		fields["content-encoding"] != nil || length > maxBody {
		r.skip = length
		return r.pass(out, size)
	}

	if len(r.held) < size+length {
		expect := fields["expect"]
		if len(expect) > 0 && bytes.EqualFold([]byte(expect[0]), []byte("100-continue")) && !r.continued {
			// Die Kasse wartet auf Freigabe, der Kopf wird aber noch zurückgehalten.
			r.continued = true
			r.sendContinue()
		}
		return false
	}
	body := r.held[size : size+length]
	newBody := addSingleAmount(body)
	changed := !bytes.Equal(newBody, body)
	message := bytes.Clone(head)
	if changed {
		message = lengthHdr.ReplaceAll(message, []byte("${1}"+strconv.Itoa(len(newBody))))
	}
	if r.continued { // bereits beantwortet, sonst käme ein zweites "100 Continue"
		message = expectHdr.ReplaceAll(message, nil)
	}
	r.continued = false
	message = append(message, newBody...)
	r.held = r.held[size+length:]
	*out = append(*out, message...)
	if changed {
		r.onChange(message)
	}
	return true
}
