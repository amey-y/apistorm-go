package smpp

import (
	"encoding/binary"
	"encoding/hex"
	"math/rand/v2"
	"strings"
	"unicode/utf16"

	"apistorm/internal/model"
	"apistorm/internal/sms"
)

type encoding struct {
	Name       string `json:"name"`
	Label      string `json:"label"`
	DataCoding byte   `json:"dataCoding"`
	codec      string
}

// Encodings are the choices of the page; "auto" is GSM 7-bit when possible and UCS-2 otherwise.
var Encodings = []encoding{
	{"gsm7", "GSM 7-bit", 0x00, "gsm7"},
	{"gsm7_packed", "GSM 7-bit, packed", 0x00, "packed"},
	{"ascii", "ASCII (IA5)", 0x01, "ascii"},
	{"latin1", "Latin-1", 0x03, "latin1"},
	{"latin1_dc0", "Latin-1 with data coding 0", 0x00, "latin1"},
	{"ucs2", "UCS-2 (Unicode)", 0x08, "ucs2"},
	{"binary", "Binary (text is hex)", 0x04, "binary"},
}

// LongModes say how messages with several parts are sent.
var LongModes = []string{"udh", "udh16", "sar", "payload", "truncate"}

type Part struct {
	Data []byte
	ESM  byte
	TLVs []TLV
	Text string
}

type Message struct {
	Encoding   string `json:"encoding"`
	DataCoding byte   `json:"dataCoding"`
	Units      int    `json:"units"` // septets or bytes
	UnitName   string `json:"unitName"`
	Single     int    `json:"single"`  // units that fit into one message
	PerPart    int    `json:"perPart"` // and into each part of a long one
	Unusual    string `json:"unusual"` // characters that make UCS-2 necessary, or get lost
	Truncated  bool   `json:"truncated,omitempty"`
	Parts      []Part `json:"-"`
}

func bad(f string, a ...any) error { return model.Errf(400, f, a...) }

func (e *encoding) encode(s string) []byte {
	switch e.codec {
	case "gsm7":
		return sms.Septets(s)
	case "packed":
		return sms.Pack(sms.Septets(s), 0)
	case "ucs2":
		var b []byte
		for _, u := range utf16.Encode([]rune(s)) {
			b = binary.BigEndian.AppendUint16(b, u)
		}
		return b
	}
	limit := rune(0xFF)
	if e.codec == "ascii" {
		limit = 0x7F
	}
	b := make([]byte, 0, len(s))
	for _, r := range s {
		if r > limit {
			r = '?'
		}
		b = append(b, byte(r))
	}
	return b
}

// width is the size of a character in septets or bytes.
func (e *encoding) width(r rune) int {
	switch e.codec {
	case "gsm7", "packed":
		return max(1, len(sms.Septets(string(r))))
	case "ucs2":
		return 2 * max(1, utf16.RuneLen(r))
	}
	return 1
}

func (e *encoding) loses(r rune) bool {
	switch e.codec {
	case "gsm7", "packed":
		b := sms.Septets(string(r))
		return r != '?' && len(b) == 1 && b[0] == '?'
	case "ascii":
		return r > 0x7F
	case "latin1":
		return r > 0xFF
	}
	return false
}

func (e *encoding) cut(s string, limit int) []string {
	var out []string
	from, size := 0, 0
	for i, r := range s {
		w := e.width(r)
		if size+w > limit && i > from {
			out = append(out, s[from:i])
			from, size = i, 0
		}
		size += w
	}
	return append(out, s[from:])
}

// Encode turns a text into the parts that are sent. dataCoding replaces the value that belongs to the encoding.
func Encode(text, name, long string, dataCoding *int) (*Message, error) {
	if name == "" || name == "auto" {
		name = "gsm7"
		if sms.Measure(text).Encoding == "UCS-2" {
			name = "ucs2"
		}
	}
	var e *encoding
	for i := range Encodings {
		if Encodings[i].Name == name {
			e = &Encodings[i]
		}
	}
	if e == nil {
		return nil, bad("Unknown encoding %q", name)
	}
	if long == "" {
		long = "udh"
	}
	m := &Message{Encoding: name, DataCoding: e.DataCoding, UnitName: "bytes", Single: 140}
	if dataCoding != nil {
		if *dataCoding < 0 || *dataCoding > 255 {
			return nil, bad("The data coding must be between 0 and 255")
		}
		m.DataCoding = byte(*dataCoding)
	}
	if e.codec == "binary" {
		raw, err := hex.DecodeString(strings.Join(strings.Fields(text), ""))
		if err != nil {
			return nil, bad("Binary messages must be written as hex digits, for example 0A FF 31")
		}
		m.Units, m.PerPart = len(raw), 140
		m.Parts = []Part{{Data: raw, Text: text}}
		if len(raw) > 140 {
			if long == "truncate" {
				m.Parts[0].Data, m.Truncated = raw[:140], true
			} else {
				m.Parts[0] = Part{TLVs: []TLV{{tagPayload, raw}}, Text: text}
			}
		}
		return m, nil
	}
	seen := map[rune]bool{}
	for _, r := range text {
		m.Units += e.width(r)
		if e.loses(r) && !seen[r] && len(seen) < 50 {
			seen[r] = true
			m.Unusual += string(r)
		}
	}
	if name == "ucs2" {
		m.Unusual = sms.Measure(text).Unusual
	}
	header := 6
	if long == "udh16" {
		header = 7
	}
	m.PerPart = 140 - header
	switch { // with data coding 0 the message centre sends septets, also when Latin-1 goes in
	case e.DataCoding == 0:
		m.UnitName, m.Single, m.PerPart = "septets", 160, (140-header)*8/7
	case e.codec == "ucs2":
		m.PerPart &^= 1
	}
	if m.Units <= m.Single {
		m.Parts = []Part{{Data: e.encode(text), Text: text}}
		return m, nil
	}
	switch long {
	case "truncate":
		t := e.cut(text, m.Single)[0]
		m.Parts, m.Truncated = []Part{{Data: e.encode(t), Text: t}}, true
		return m, nil
	case "payload":
		m.Parts = []Part{{TLVs: []TLV{{tagPayload, e.encode(text)}}, Text: text}}
		return m, nil
	case "udh", "udh16", "sar":
	default:
		return nil, bad("Long messages can be sent as udh, udh16, sar, payload or truncate, not as %q", long)
	}
	texts := e.cut(text, m.PerPart)
	if len(texts) > 255 {
		return nil, bad("The message needs %d parts, and only 255 are possible", len(texts))
	}
	ref, total := uint16(rand.Uint32()), byte(len(texts))
	for i, t := range texts {
		p := Part{Text: t, ESM: 0x40}
		n := byte(i + 1)
		var udh []byte
		switch long {
		case "sar":
			p.ESM, p.Data = 0, e.encode(t)
			p.TLVs = []TLV{{tagSARRef, binary.BigEndian.AppendUint16(nil, ref)}, {tagSARTotal, []byte{total}}, {tagSARSeq, []byte{n}}}
			m.Parts = append(m.Parts, p)
			continue
		case "udh16":
			udh = []byte{6, 8, 4, byte(ref >> 8), byte(ref), total, n}
		default:
			udh = []byte{5, 0, 3, byte(ref), total, n}
		}
		if e.codec == "packed" { // the text starts at the next whole septet after the header
			p.Data = append(udh, sms.Pack(sms.Septets(t), (7-len(udh)*8%7)%7)...)
		} else {
			p.Data = append(udh, e.encode(t)...)
		}
		m.Parts = append(m.Parts, p)
	}
	return m, nil
}

// concat is the place of a part in a long message.
type concat struct {
	ref         uint16
	total, part byte
}

func splitUDH(b []byte) (*concat, []byte, int) {
	if len(b) == 0 || int(b[0])+1 > len(b) {
		return nil, b, 0
	}
	n := int(b[0]) + 1
	var c *concat
	for h := b[1:n]; len(h) >= 2 && len(h) >= 2+int(h[1]); h = h[2+int(h[1]):] {
		v := h[2 : 2+int(h[1])]
		if h[0] == 0 && len(v) == 3 {
			c = &concat{uint16(v[0]), v[1], v[2]}
		} else if h[0] == 8 && len(v) == 4 {
			c = &concat{binary.BigEndian.Uint16(v), v[2], v[3]}
		}
	}
	return c, b[n:], n
}

func (m *SM) concat() *concat {
	if m.ESM&0x40 != 0 {
		c, _, _ := splitUDH(m.Message)
		return c
	}
	ref, a := tlv(m.TLVs, tagSARRef)
	total, b := tlv(m.TLVs, tagSARTotal)
	part, c := tlv(m.TLVs, tagSARSeq)
	if a && b && c && len(ref) == 2 && len(total) == 1 && len(part) == 1 {
		return &concat{binary.BigEndian.Uint16(ref), total[0], part[0]}
	}
	return nil
}

// Decode reads the text of a message. alphabet says what data coding 0 means at this message centre: gsm7 (default), gsm7_packed or latin1.
func Decode(m *SM, alphabet string) string {
	b, udh := m.Message, 0
	if m.ESM&0x40 != 0 {
		_, b, udh = splitUDH(b)
	}
	dc := m.DataCoding
	switch { // general data coding groups of GSM 03.38
	case dc&0xC0 == 0 && dc >= 0x10:
		dc = map[byte]byte{0x00: 0, 0x04: 4, 0x08: 8, 0x0C: 0}[dc&0x0C]
	case dc&0xF0 == 0xF0:
		dc = dc & 0x04
	}
	switch dc {
	case 8:
		u := make([]uint16, len(b)/2)
		for i := range u {
			u[i] = binary.BigEndian.Uint16(b[2*i:])
		}
		return string(utf16.Decode(u))
	case 2, 4:
		return hex.EncodeToString(b)
	case 0:
		switch alphabet {
		case "gsm7_packed":
			return sms.Text7(sms.Unpack(b, (7-udh*8%7)%7))
		case "latin1":
			return fromLatin1(b)
		}
		for _, c := range b {
			if c > 0x7F { // cannot be unpacked GSM 7-bit
				return fromLatin1(b)
			}
		}
		return sms.Text7(b)
	}
	return fromLatin1(b)
}

func fromLatin1(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}
