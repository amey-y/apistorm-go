package smpp

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net"
	"strconv"
	"strings"
	"time"

	"apistorm/internal/load"
)

// Param is an optional parameter (TLV) as entered in the page.
type Param struct {
	Tag   string `json:"tag"`  // 0x1400 or 5120
	Type  string `json:"type"` // string, cstring, hex, int8, int16 or int32
	Value string `json:"value"`
}

// Submit describes a message. From, To, Text and the values of Params may contain {{variables}}.
type Submit struct {
	From        string  `json:"from"`
	To          string  `json:"to"`
	Text        string  `json:"text"`
	Encoding    string  `json:"encoding"` // auto or one of Encodings
	Long        string  `json:"long"`     // one of LongModes
	DataCoding  *int    `json:"dataCoding"`
	SourceTON   *int    `json:"sourceTon"` // nil chooses by the form of the sender
	SourceNPI   *int    `json:"sourceNpi"`
	DestTON     *int    `json:"destTon"`
	DestNPI     *int    `json:"destNpi"`
	ServiceType string  `json:"serviceType"`
	ESM         int     `json:"esmClass"`
	ProtocolID  int     `json:"protocolId"`
	Priority    int     `json:"priority"`
	Validity    string  `json:"validity"`
	Schedule    string  `json:"schedule"`
	Report      int     `json:"report"` // registered_delivery: 0 none, 1 always, 2 failures only
	Params      []Param `json:"params"`
	AsTyped     bool    `json:"asTyped"` // send numbers with +, spaces and so on
	Retries     int     `json:"retries"` // after "too fast" and "queue full"
	RetryMs     int     `json:"retryMs"`
}

func DefaultSubmit() Submit {
	return Submit{From: "ApiStorm", Text: "Hello from ApiStorm", To: "{{number}}", Encoding: "auto", Long: "udh", Report: 1, Params: []Param{}, Retries: 3, RetryMs: 250}
}

// UnmarshalJSON starts with the defaults.
func (s *Submit) UnmarshalJSON(b []byte) error {
	type plain Submit
	x := plain(DefaultSubmit())
	x.Params = nil
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	if *s = Submit(x); s.Params == nil {
		s.Params = []Param{}
	}
	return nil
}

func (p *Param) encode(value string) (TLV, error) {
	tag, err := strconv.ParseUint(strings.TrimSpace(p.Tag), 0, 16)
	if err != nil || tag == 0 {
		return TLV{}, bad("The tag %q of an optional parameter is not valid. Write it like 0x1400.", p.Tag)
	}
	t := TLV{Tag: uint16(tag)}
	number := func(bits int) (uint64, error) {
		n, err := strconv.ParseUint(strings.TrimSpace(value), 0, bits)
		if err != nil {
			return 0, bad("The optional parameter %s needs a number that fits into %d bits, not %q", p.Tag, bits, value)
		}
		return n, nil
	}
	var n uint64
	switch p.Type {
	case "", "string":
		t.Value = []byte(value)
	case "cstring":
		t.Value = append([]byte(value), 0)
	case "hex":
		if t.Value, err = hex.DecodeString(strings.Join(strings.Fields(strings.TrimPrefix(value, "0x")), "")); err != nil {
			err = bad("The optional parameter %s must be written as hex digits", p.Tag)
		}
	case "int8":
		n, err = number(8)
		t.Value = []byte{byte(n)}
	case "int16":
		n, err = number(16)
		t.Value = binary.BigEndian.AppendUint16(nil, uint16(n))
	case "int32":
		n, err = number(32)
		t.Value = binary.BigEndian.AppendUint32(nil, uint32(n))
	default:
		err = bad("Unknown type %q of an optional parameter", p.Type)
	}
	if err == nil && len(t.Value) > 0xFFFF {
		err = bad("The optional parameter %s is too long", p.Tag)
	}
	return t, err
}

// Clean removes the usual decoration of phone numbers.
func Clean(n string) string {
	n = strings.Map(func(r rune) rune {
		if strings.ContainsRune(" -()./\t\u00a0", r) {
			return -1
		}
		return r
	}, n)
	if x, ok := strings.CutPrefix(n, "+"); ok {
		return x
	}
	return strings.TrimPrefix(n, "00")
}

func digits(s string) bool {
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return s != ""
}

func octet(v *int, def byte) byte {
	if v == nil {
		return def
	}
	return byte(*v)
}

// Check finds mistakes that do not depend on variables.
func (s *Submit) Check() error {
	for _, x := range []struct {
		what string
		v    *int
	}{{"TON of the sender", s.SourceTON}, {"NPI of the sender", s.SourceNPI}, {"TON of the number", s.DestTON}, {"NPI of the number", s.DestNPI}, {"data coding", s.DataCoding}, {"esm_class", &s.ESM}, {"protocol id", &s.ProtocolID}, {"priority", &s.Priority}, {"registered_delivery", &s.Report}} {
		if x.v != nil && (*x.v < 0 || *x.v > 255) {
			return bad("The value for %s must be between 0 and 255", x.what)
		}
	}
	if s.Retries < 0 || s.Retries > 100 || s.RetryMs < 0 || s.RetryMs > 60_000 {
		return bad("Up to 100 retries with a pause of at most 60000 ms are possible")
	}
	for _, p := range s.Params {
		if strings.Contains(p.Value, "{{") {
			p.Value = map[string]string{"hex": "00", "int8": "0", "int16": "0", "int32": "0"}[p.Type]
		}
		if _, err := p.encode(p.Value); err != nil {
			return err
		}
	}
	if s.Text == "" {
		return nil
	}
	if s.Encoding == "binary" && strings.Contains(s.Text, "{{") {
		return nil
	}
	_, err := Encode(s.Text, s.Encoding, s.Long, s.DataCoding)
	return err
}

// Built is a message with its values filled in, ready to send.
type Built struct {
	From, To, Text string
	Message        *Message
	Parts          []*SM
}

func (s *Submit) Build(expand func(string) string) (*Built, error) {
	b := &Built{From: expand(s.From), To: expand(s.To), Text: expand(s.Text)}
	if !s.AsTyped {
		b.To = Clean(b.To)
	}
	m, err := Encode(b.Text, s.Encoding, s.Long, s.DataCoding)
	if err != nil {
		return nil, err
	}
	b.Message = m
	var extra []TLV
	for i := range s.Params {
		t, err := s.Params[i].encode(expand(s.Params[i].Value))
		if err != nil {
			return nil, err
		}
		extra = append(extra, t)
	}
	ton, npi := byte(5), byte(0) // a name
	if f := strings.TrimPrefix(b.From, "+"); digits(f) {
		if ton, npi = 1, 1; len(f) <= 8 { // a short code
			ton, npi = 3, 0
		}
	}
	for _, p := range m.Parts {
		b.Parts = append(b.Parts, &SM{ServiceType: s.ServiceType, SourceTON: octet(s.SourceTON, ton), SourceNPI: octet(s.SourceNPI, npi), Source: b.From, DestTON: octet(s.DestTON, 1), DestNPI: octet(s.DestNPI, 1), Dest: b.To,
			ESM: byte(s.ESM) | p.ESM, ProtocolID: byte(s.ProtocolID), Priority: byte(s.Priority), Schedule: expand(s.Schedule), Validity: expand(s.Validity), RegisteredDelivery: byte(s.Report), DataCoding: m.DataCoding,
			Message: p.Data, TLVs: append(p.TLVs[:len(p.TLVs):len(p.TLVs)], extra...)})
	}
	return b, nil
}

func (b *Built) size() (n int) {
	for _, p := range b.Parts {
		n += len(p.Message)
	}
	return n
}

// Line is the full story of one part, for the file with all messages of a run.
type Line struct {
	At            time.Time
	From, To      string
	Text          string // on the first part only
	Encoding      string
	Part, Parts   int
	Status        string
	MessageID     string
	Took          time.Duration
	Report, Error string
	ReportTook    time.Duration
}

// Job sends messages for a load test.
type Job struct {
	Client *Client
	Submit Submit
	Expand func(n, vu int, data map[string]any) func(string) string
	Record func(Line) // optional; called when nothing more can happen to a part
	Done   func()
}

func (j *Job) Protocol() string { return "smpp" }

func (j *Job) Target() load.TargetRequest {
	p := j.Client.p
	return load.TargetRequest{Name: "Messages", Method: "SMPP", URL: net.JoinHostPort(p.Host, strconv.Itoa(p.Port)) + " (" + p.Name + ")"}
}

func (j *Job) Close() {
	if j.Done != nil {
		j.Done()
	}
}

// class puts SMPP statuses into the classes of HTTP, which the charts know.
func class(s uint32) int {
	switch s {
	case 0:
		return 200
	case StatusThrottled, StatusQueueFull:
		return 429
	case StatusSystemError, 0xFE, 0xFF, 0x64:
		return 500
	}
	return 400
}

// Class is the same for statistics of the server; lost messages are 0.
func Class(s uint32, lost bool) int {
	if lost {
		return 0
	}
	return class(s)
}

func (j *Job) Send(ctx context.Context, n, vu int, data map[string]any, r *load.Reporter) bool {
	b, err := j.Submit.Build(j.Expand(n, vu, data))
	if err != nil {
		r.Sent(load.Sent{Err: err.Error(), Failed: true})
		return false
	}
	for i, p := range b.Parts {
		line := Line{At: time.Now(), From: b.From, To: b.To, Encoding: b.Message.Encoding, Part: i + 1, Parts: len(b.Parts)}
		if i == 0 {
			line.Text = b.Text
		}
		var x Response
		for try := 1; ; try++ {
			x = j.Client.Submit(ctx, p)
			if x.Cancelled {
				return false
			}
			again := x.Err == nil && class(x.Status) == 429 && try <= j.Submit.Retries
			s := load.Sent{Code: StatusName(x.Status), Status: class(x.Status), Took: x.Took, In: x.In, Out: x.Out, Failed: x.Err != nil || x.Status != 0, Address: b.To, Body: b.Text}
			if x.Err != nil {
				s.Err = x.Err.Error()
			}
			if again {
				s.Code, s.Failed = s.Code+" (tried again)", false
			}
			r.Sent(s)
			if !again || !sleep(ctx, time.Duration(j.Submit.RetryMs*try)*time.Millisecond) {
				break
			}
		}
		if !x.At.IsZero() {
			line.At = x.At
		}
		line.Took, line.MessageID, line.Status = x.Took, x.MessageID, StatusName(x.Status)
		if x.Err != nil {
			line.Status = x.Err.Error()
		}
		if x.Err != nil || x.Status != 0 {
			if j.Record != nil {
				j.Record(line)
			}
			return false // the other parts would be useless without this one
		}
		if p.RegisteredDelivery&3 == 1 {
			r.Expect(x.MessageID, x.At, func(c load.Callback, d time.Duration, arrived bool) {
				if j.Record == nil {
					return
				}
				if arrived {
					line.Report, line.Error, line.ReportTook = c.Status, c.Error, d
				}
				j.Record(line)
			})
		} else if j.Record != nil {
			j.Record(line)
		}
	}
	return true
}
