package smpp

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apistorm/internal/load"
	"apistorm/internal/sms"
)

func TestEncode(t *testing.T) {
	long := strings.Repeat("a", 159) + "€" // 161 septets
	dc := 0xF1
	for _, x := range []struct {
		text, enc, long string
		dc              *int
		name            string
		coding          byte
		units, parts    int
		first           string // start of the first part in hex
	}{
		{"Hi @€", "auto", "", nil, "gsm7", 0, 6, 1, "486920001b65"},
		{"hellohello", "gsm7_packed", "", nil, "gsm7_packed", 0, 10, 1, "e8329bfd4697d9ec37"},
		{"नमस्ते", "auto", "", nil, "ucs2", 8, 12, 1, "0928"},
		{"é", "latin1", "", nil, "latin1", 3, 1, 1, "e9"},
		{"é", "latin1", "", &dc, "latin1", 0xF1, 1, 1, "e9"},
		{"0A ff", "binary", "", nil, "binary", 4, 2, 1, "0aff"},
		{long, "auto", "udh", nil, "gsm7", 0, 161, 2, "050003"},
		{long, "auto", "udh16", nil, "gsm7", 0, 161, 2, "060804"},
		{long, "auto", "sar", nil, "gsm7", 0, 161, 2, "61"},
		{long, "auto", "payload", nil, "gsm7", 0, 161, 1, ""},
		{long, "auto", "truncate", nil, "gsm7", 0, 161, 1, "61"},
		{strings.Repeat("😀", 35), "auto", "", nil, "ucs2", 8, 140, 1, "d83d"},
		{strings.Repeat("😀", 36), "auto", "", nil, "ucs2", 8, 144, 2, "050003"},
	} {
		m, err := Encode(x.text, x.enc, x.long, x.dc)
		if err != nil {
			t.Fatal(x.text, err)
		}
		if m.Encoding != x.name || m.DataCoding != x.coding || m.Units != x.units || len(m.Parts) != x.parts || !strings.HasPrefix(hex.EncodeToString(m.Parts[0].Data), x.first) {
			t.Errorf("%.20s %s %s: %+v %x", x.text, x.enc, x.long, m, m.Parts[0].Data)
		}
	}
	// the parts together are the text, and no part is too large
	for _, enc := range []string{"gsm7", "gsm7_packed", "ucs2", "latin1"} {
		for _, mode := range []string{"udh", "udh16", "sar"} {
			for n := 150; n < 180; n++ {
				text := strings.Repeat("x", n) + strings.Repeat("{}é", 70)
				m, err := Encode(text, enc, mode, nil)
				if err != nil {
					t.Fatal(err)
				}
				var sb strings.Builder
				for i, p := range m.Parts {
					sm := &SM{ESM: p.ESM, DataCoding: m.DataCoding, Message: p.Data, TLVs: p.TLVs}
					c := sm.concat()
					if c == nil || int(c.part) != i+1 || int(c.total) != len(m.Parts) {
						t.Fatal("place of the part", c)
					}
					if (enc == "gsm7_packed" || enc == "ucs2" || enc == "latin1") && len(p.Data) > 140 {
						t.Fatal(enc, mode, len(p.Data))
					}
					sb.WriteString(Decode(sm, map[string]string{"gsm7_packed": "gsm7_packed"}[enc]))
				}
				if sb.String() != text {
					t.Fatalf("%s %s %d: %q", enc, mode, n, sb.String())
				}
			}
		}
	}
	for _, x := range [][3]string{{"x", "morse", ""}, {"xx", "binary", ""}, {long, "gsm7", "pigeon"}, {strings.Repeat("a", 153*256), "gsm7", "udh"}} {
		if _, err := Encode(x[0], x[1], x[2], nil); err == nil {
			t.Error("accepted:", x[1], x[2])
		}
	}
	// the page counts segments with the same rules
	for n := 1; n < 400; n++ {
		for _, s := range []string{strings.Repeat("a", n) + "€", strings.Repeat("ж", n), strings.Repeat("{", n)} {
			m, _ := Encode(s, "auto", "", nil)
			if c := sms.Measure(s); c.Segments != len(m.Parts) {
				t.Fatalf("%d: %d segments, %d parts", n, c.Segments, len(m.Parts))
			}
		}
	}
}

func TestDecodeSMIsRobust(t *testing.T) {
	m := &SM{Source: "APP", Dest: "4915112345678", Message: []byte("hello"), TLVs: []TLV{{0x1400, []byte("110")}}}
	b, _ := m.encode()
	got, err := decodeSM(SubmitSM, b)
	if err != nil || got.Dest != m.Dest || string(got.Message) != "hello" || string(got.TLVs[0].Value) != "110" {
		t.Fatal(got, err)
	}
	for i := range b {
		for _, cmd := range []uint32{SubmitSM, DataSM, BindTransceiver, BindTransceiver | respBit} {
			Describe(&PDU{Cmd: cmd, Body: b[:i]}) // must not panic
		}
	}
	if d := fmt.Sprint(Describe(&PDU{Cmd: BindTransmitter, Body: (&bindInfo{systemID: "me", password: "hunter22"}).encode()})); strings.Contains(d, "hunter22") {
		t.Error("the password is shown")
	}
}

func port(t testing.TB) int {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	return l.Addr().(*net.TCPAddr).Port
}

func centre(t testing.TB, change func(*SMSCConfig)) (*SMSC, SMSCConfig) {
	cfg := DefaultSMSC()
	cfg.Host, cfg.Port, cfg.ReportMs, cfg.ReportJitMs = "127.0.0.1", port(t), 0, 0
	cfg.Outcomes = []Outcome{{"DELIVRD", 1, "000"}}
	if change != nil {
		change(&cfg)
	}
	s, err := StartSMSC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s, cfg
}

func connect(t testing.TB, port int, h Hooks, change func(*Profile)) *Client {
	p := DefaultProfile()
	p.Port, p.SystemID, p.Password, p.StaggerMs = port, "app", "secret", 0
	if change != nil {
		change(&p)
	}
	if err := p.Check(); err != nil {
		t.Fatal(err)
	}
	c := NewClient(p, h)
	c.Start()
	t.Cleanup(c.Close)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = c.WaitBound(ctx)
	return c
}

func until(t testing.TB, what string, fn func() bool) {
	t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if fn() {
			return
		}
	}
	t.Fatal("this did not happen: " + what)
}

func TestSendAndReport(t *testing.T) {
	for _, kind := range []string{"TRX", "TX"} {
		for _, ids := range []string{"hex", "decimal", "uuid", "mixed"} {
			s, cfg := centre(t, func(c *SMSCConfig) { c.IDs = ids })
			s.Serve()
			c := connect(t, cfg.Port, Hooks{}, func(p *Profile) {
				if p.BindType = kind; kind == "TX" {
					p.RXBinds = 1
				}
			})
			until(t, "a receiver", func() bool { _, r := c.Bound(); return r > 0 })
			m, _ := Encode("Grüße "+strings.Repeat("{x}", 80), "auto", "udh", nil)
			got := make(chan load.Callback, 10)
			for _, p := range m.Parts {
				r := c.Submit(context.Background(), &SM{Source: "APP", Dest: "4915112345678", ESM: p.ESM, DataCoding: m.DataCoding, RegisteredDelivery: 1, Message: p.Data})
				if r.Err != nil || r.Status != 0 || r.MessageID == "" {
					t.Fatal(r)
				}
				c.Track(r.MessageID, "run", r.At, 5*time.Second, func(x load.Callback, d time.Duration) { got <- x }, func() { got <- load.Callback{Status: "missed"} })
			}
			for range m.Parts {
				if x := <-got; x.Status != "DELIVRD" || x.Error != "000" {
					t.Error(kind, ids, x)
				}
			}
			l := s.Messages(10)
			if len(l) != 1 || l[0].Parts != len(m.Parts) || l[0].Text != "Grüße "+strings.Repeat("{x}", 80) || l[0].From != "APP" || len(l[0].IDs) != len(m.Parts) {
				t.Errorf("received: %+v", l)
			}
			_, st := c.Status()
			if st.Accepted != int64(len(m.Parts)) || st.Unmatched != 0 || st.Receipts["DELIVRD"] != int64(len(m.Parts)) {
				t.Errorf("%s %s: %+v", kind, ids, st)
			}
		}
	}
}

func TestRefusals(t *testing.T) {
	s, cfg := centre(t, func(c *SMSCConfig) {
		c.SystemID, c.Password, c.MaxBinds = "app", "secret", 2
		c.Rules = []Rule{{Number: "*0000", Status: StatusSubmitFail}, {Number: "*1111", State: "undeliv", Error: "042"}, {Number: "*2222", State: "none"}}
	})
	s.Serve()
	bad := connect(t, cfg.Port, Hooks{}, func(p *Profile) { p.Password = "wrong" })
	if err := bad.WaitBound(context.Background()); err == nil || !strings.Contains(err.Error(), "wrong password") {
		t.Error(err)
	}
	b, _ := bad.Status()
	if b[0].State != "failed" || b[0].Reconnects != 0 {
		t.Errorf("a wrong password must not be tried again: %+v", b[0])
	}
	c := connect(t, cfg.Port, Hooks{}, func(p *Profile) { p.Binds = 3 })
	until(t, "one bind too many", func() bool {
		b, _ := c.Status()
		n, _ := c.Bound()
		return n == 2 && slices.ContainsFunc(b, func(b BindView) bool { return strings.Contains(b.Error, "ESME_RBINDFAIL") })
	})
	if r := c.Submit(context.Background(), &SM{Dest: "4910000"}); r.Status != StatusSubmitFail || r.Err != nil {
		t.Error(r)
	}
	got := make(chan load.Callback, 1)
	r := c.Submit(context.Background(), &SM{Dest: "491111", RegisteredDelivery: 1})
	c.Track(r.MessageID, "", r.At, 3*time.Second, func(x load.Callback, _ time.Duration) { got <- x }, func() { t.Error("missed") })
	if x := <-got; x.Status != "UNDELIV" || x.Error != "042" {
		t.Error(x)
	}
	missed := make(chan bool)
	r = c.Submit(context.Background(), &SM{Dest: "492222", RegisteredDelivery: 1})
	c.Track(r.MessageID, "", r.At, 100*time.Millisecond, func(load.Callback, time.Duration) { t.Error("a report that must not exist") }, func() { close(missed) })
	<-missed
	if r := c.Submit(context.Background(), &SM{Message: make([]byte, 255)}); r.Err == nil {
		t.Error("too long")
	}
}

func TestReconnectAndLostAnswers(t *testing.T) {
	s, cfg := centre(t, func(c *SMSCConfig) { c.AnswerMs = 60_000 })
	s.Serve()
	var logs atomic.Int32
	c := connect(t, cfg.Port, Hooks{Log: func(l, _ string) { logs.Add(1) }}, func(p *Profile) { p.Window = 2 })
	var wg sync.WaitGroup
	var lost atomic.Int32
	for range 5 { // 2 in flight, 3 waiting for the window
		wg.Go(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			if r := c.Submit(ctx, &SM{Dest: "49151"}); r.Err != nil {
				lost.Add(1)
			}
		})
	}
	until(t, "a full window", func() bool { b, _ := c.Status(); return b[0].InFlight == 2 })
	s.Close()
	until(t, "the end of the bind", func() bool { n, _ := c.Bound(); return n == 0 })
	cfg.AnswerMs = 0
	s2, err := StartSMSC(cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer s2.Close()
	s2.Serve()
	wg.Wait()
	if lost.Load() != 2 {
		t.Error("lost:", lost.Load())
	}
	b, st := c.Status()
	if b[0].InFlight != 0 || b[0].Reconnects == 0 || st.Lost != 2 || st.Accepted != 3 {
		t.Errorf("%+v %+v", b, st)
	}
}

func TestWindowAndLimit(t *testing.T) {
	s, cfg := centre(t, func(c *SMSCConfig) { c.MaxTPS = 50 })
	s.Serve()
	c := connect(t, cfg.Port, Hooks{}, func(p *Profile) { p.Window, p.Binds = 5, 2 })
	until(t, "two binds", func() bool { n, _ := c.Bound(); return n == 2 })
	var throttled atomic.Int32
	var wg sync.WaitGroup
	for range 300 {
		wg.Go(func() {
			if c.Submit(context.Background(), &SM{Dest: "49151"}).Status == StatusThrottled {
				throttled.Add(1)
			}
		})
	}
	wg.Wait()
	if n := throttled.Load(); n < 150 || n > 200 {
		t.Error("throttled:", n)
	}
	b, _ := c.Status()
	if b[0].Submitted < 100 || b[1].Submitted < 100 || b[0].InFlight != 0 {
		t.Errorf("not shared evenly: %+v", b)
	}
	slow := connect(t, cfg.Port, Hooks{}, func(p *Profile) { p.MaxTPS = 40 })
	from := time.Now()
	for range 21 {
		if r := slow.Submit(context.Background(), &SM{Dest: "49151"}); r.Status != 0 {
			t.Error(r)
		}
	}
	if d := time.Since(from); d < 490*time.Millisecond || d > 900*time.Millisecond {
		t.Error("21 messages with 40 per second took", d)
	}
}

func TestMessagesFromPhones(t *testing.T) {
	s, cfg := centre(t, nil)
	s.Serve()
	if s.Incoming("", "49151", "APP", "nobody") == nil {
		t.Error("nobody is connected")
	}
	in := make(chan *Inbound, 5)
	var traced atomic.Int32
	connect(t, cfg.Port, Hooks{Inbound: func(x *Inbound) { in <- x }, Trace: func(int, bool, *PDU) { traced.Add(1) }}, nil)
	text := "Привет " + strings.Repeat("ж", 100)
	if err := s.Incoming("app", "49151", "APP", text); err != nil {
		t.Fatal(err)
	}
	if x := <-in; x.Kind != "message" || x.Text != text || x.Parts != 2 || x.From != "49151" {
		t.Errorf("%+v", x)
	}
	if traced.Load() < 4 {
		t.Error("trace:", traced.Load())
	}
}

func TestKeepalive(t *testing.T) {
	ln, _ := net.Listen("tcp", "127.0.0.1:0")
	defer ln.Close()
	go func() { // answers binds, then nothing
		for {
			n, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				b := make([]byte, 1000)
				k, _ := n.Read(b)
				if k > 16 {
					_, _ = n.Write((&PDU{Cmd: BindTransceiver | respBit, Seq: 1, Body: []byte("x\x00")}).Bytes())
				}
				for {
					if _, err := n.Read(b); err != nil {
						return
					}
				}
			}()
		}
	}()
	c := connect(t, ln.Addr().(*net.TCPAddr).Port, Hooks{}, func(p *Profile) { p.EnquireSec, p.ResponseSec = 1, 1 })
	until(t, "the silent connection is closed", func() bool { b, _ := c.Status(); return strings.Contains(b[0].Error, "enquire_link") })
	if r := c.Submit(context.Background(), &SM{}); r.Err == nil {
		t.Error("no answer is possible")
	}
}

func BenchmarkSubmit(b *testing.B) {
	s, cfg := centre(b, nil)
	s.Serve()
	c := connect(b, cfg.Port, Hooks{}, func(p *Profile) { p.Binds, p.Window = 4, 100 })
	b.SetParallelism(40)
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if r := c.Submit(context.Background(), &SM{Source: "APP", Dest: "4915112345678", Message: []byte("hello world")}); r.Err != nil {
				b.Error(r.Err)
			}
		}
	})
}
