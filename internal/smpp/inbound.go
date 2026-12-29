package smpp

import (
	"math/big"
	"regexp"
	"strings"
	"sync"
	"time"

	"apistorm/internal/load"
)

// Inbound is something the message centre delivered: a report about a message, or a message from a phone.
type Inbound struct {
	At         time.Time `json:"at"`
	Bind       int       `json:"bind"`
	Kind       string    `json:"kind"` // report or message
	From       string    `json:"from"`
	To         string    `json:"to"`
	Text       string    `json:"text"`
	DataCoding byte      `json:"dataCoding"`
	Parts      int       `json:"parts,omitempty"`
	Missing    int       `json:"missing,omitempty"` // parts that never arrived

	MessageID string  `json:"messageId,omitempty"`
	State     string  `json:"state,omitempty"` // DELIVRD, UNDELIV ...
	Error     string  `json:"error,omitempty"`
	Matched   bool    `json:"matched,omitempty"`
	LatencyMs float64 `json:"latencyMs,omitempty"`
}

var (
	receiptID    = regexp.MustCompile(`(?is)\bid:\s*(\S+)`)
	receiptState = regexp.MustCompile(`(?is)\bstat:\s*(\w+)`)
	receiptError = regexp.MustCompile(`(?is)\berr:\s*(\w+)`)
)

func (m *SM) isReport() bool {
	switch m.ESM & 0x3C {
	case 0x04, 0x08, 0x20: // delivery receipt, acknowledgement, intermediate notification
		return true
	}
	_, ok := tlv(m.TLVs, tagReceiptedID)
	return ok
}

func (c *Client) inbound(bind int, m *SM) {
	in := &Inbound{At: time.Now(), Bind: bind, Kind: "message", From: m.Source, To: m.Dest, DataCoding: m.DataCoding}
	if !m.isReport() {
		in.Text = Decode(m, c.p.Alphabet)
		c.mu.Lock()
		c.stats.Messages++
		c.mu.Unlock()
		if p := m.concat(); p != nil && p.total > 1 {
			if in = c.asm.add(in, p); in == nil {
				return
			}
		}
		c.h.Inbound(in)
		return
	}
	in.Kind = "report"
	if m.DataCoding == 8 {
		in.Text = Decode(m, "")
	} else { // reports are ASCII, whatever the data coding says
		in.Text = fromLatin1(m.Message)
	}
	first := func(re *regexp.Regexp) string {
		if f := re.FindStringSubmatch(in.Text); f != nil {
			return f[1]
		}
		return ""
	}
	in.MessageID, in.State, in.Error = first(receiptID), strings.ToUpper(first(receiptState)), first(receiptError)
	if v, ok := tlv(m.TLVs, tagReceiptedID); ok {
		if id := (&reader{b: v}).str(); id != "" {
			in.MessageID = id
		}
	}
	if v, ok := tlv(m.TLVs, tagMessageState); ok && len(v) == 1 && in.State == "" {
		in.State = states[v[0]]
	}
	if v, ok := tlv(m.TLVs, tagNetworkError); ok && len(v) == 3 && in.Error == "" {
		in.Error = big.NewInt(int64(v[1])<<8 | int64(v[2])).String()
	}
	final := in.State != "ENROUTE" && in.State != "ACCEPTD" && m.ESM&0x3C != 0x20
	w, at := c.rec.arrived(in, final)
	if w != nil {
		in.Matched, in.LatencyMs = true, float64(at.Microseconds())/1000
	}
	c.mu.Lock()
	c.stats.Reports++
	if w == nil {
		c.stats.Unmatched++
	}
	name := in.State
	if name == "" || c.stats.Receipts[name] == 0 && len(c.stats.Receipts) >= 50 {
		name = "other"
	}
	c.stats.Receipts[name]++
	c.mu.Unlock()
	c.h.Inbound(in)
	if w != nil && final {
		w.match(load.Callback{Method: "DLR", Path: in.To, Body: in.Text, Status: in.State, Error: in.Error}, at)
	}
}

/* ------------------------------------------------- reports and messages */

type expected struct {
	run      string
	sentAt   time.Time
	deadline time.Time
	match    func(load.Callback, time.Duration)
	missed   func()
}

// receipts connects delivery reports with messages. A report can arrive before the answer that contains its id.
type receipts struct {
	mu    sync.Mutex
	m     map[string]*expected
	early map[string]*Inbound
	order []string
	swept time.Time
}

func (r *receipts) init() { r.m, r.early = map[string]*expected{}, map[string]*Inbound{} }

// canon ignores upper and lower case and leading zeros, about which message centres often disagree with themselves.
func canon(id string) string {
	id = strings.TrimLeft(strings.ToLower(strings.TrimSpace(id)), "0")
	if id == "" {
		return "0"
	}
	return id
}

// other is the same number in the other notation: some answer with a hexadecimal id and report a decimal one, or the reverse.
func other(id string) []string {
	var out []string
	n := new(big.Int)
	if len(id) > 40 {
		return nil
	}
	if _, ok := n.SetString(id, 10); ok {
		out = append(out, n.Text(16))
	}
	if _, ok := n.SetString(id, 16); ok {
		out = append(out, n.Text(10))
	}
	return out
}

func (r *receipts) arrived(in *Inbound, final bool) (*expected, time.Duration) {
	id := canon(in.MessageID)
	r.mu.Lock()
	defer r.mu.Unlock()
	w := r.m[id]
	if w == nil {
		for _, x := range other(id) {
			if w = r.m[x]; w != nil {
				id = x
				break
			}
		}
	}
	if w == nil {
		if final {
			r.early[id] = in
			if r.order = append(r.order, id); len(r.order) > 100_000 {
				delete(r.early, r.order[0])
				r.order = r.order[1:]
			}
		}
		return nil, 0
	}
	if final {
		delete(r.m, id)
	}
	return w, max(in.At.Sub(w.sentAt), 0)
}

// Track waits for the final report of a message. It makes the client usable for load tests.
func (c *Client) Track(id, run string, sentAt time.Time, timeout time.Duration, match func(load.Callback, time.Duration), missed func()) {
	r, k := &c.rec, canon(id)
	r.mu.Lock()
	in := r.early[k]
	for _, x := range other(k) {
		if in == nil {
			in = r.early[x]
			k = x
		}
	}
	if in != nil && !in.At.Before(sentAt) {
		delete(r.early, k)
		r.mu.Unlock()
		c.mu.Lock()
		c.stats.Unmatched--
		c.mu.Unlock()
		match(load.Callback{Method: "DLR", Path: in.To, Body: in.Text, Status: in.State, Error: in.Error}, in.At.Sub(sentAt))
		return
	}
	k = canon(id)
	old := r.m[k]
	r.m[k] = &expected{run, sentAt, time.Now().Add(timeout), match, missed}
	r.mu.Unlock()
	if old != nil {
		old.missed()
	}
}

func (r *receipts) remove(which func(*expected) bool) {
	var gone []*expected
	r.mu.Lock()
	for k, w := range r.m {
		if which(w) {
			delete(r.m, k)
			gone = append(gone, w)
		}
	}
	r.mu.Unlock()
	for _, w := range gone {
		w.missed()
	}
}

func (r *receipts) sweep(now time.Time) {
	if now.Sub(r.swept) < time.Second {
		r.mu.Lock()
		big := len(r.m) > 10_000
		r.mu.Unlock()
		if big { // looking through many entries five times a second would cost too much
			return
		}
	}
	r.swept = now
	r.remove(func(w *expected) bool { return now.After(w.deadline) })
}

func (r *receipts) close() { r.remove(func(*expected) bool { return true }) }

func (c *Client) Untrack(run string) { c.rec.remove(func(w *expected) bool { return w.run == run }) }

type puzzle struct {
	in    *Inbound
	parts map[byte]string
	total byte
	last  time.Time
}

// assembler joins the parts of long messages from phones.
type assembler struct {
	mu sync.Mutex
	m  map[string]*puzzle
}

const partsWait = 10 * time.Minute

func (a *assembler) add(in *Inbound, p *concat) *Inbound {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.m == nil {
		a.m = map[string]*puzzle{}
	}
	k := in.From + "\x00" + in.To + "\x00" + big.NewInt(int64(p.ref)).String()
	x := a.m[k]
	if x == nil || x.total != p.total {
		if len(a.m) >= 10_000 {
			return in
		}
		x = &puzzle{in: in, parts: map[byte]string{}, total: p.total}
		a.m[k] = x
	}
	x.parts[p.part], x.last = in.Text, in.At
	if len(x.parts) < int(p.total) {
		return nil
	}
	delete(a.m, k)
	x.in.At = in.At
	return x.finish()
}

func (x *puzzle) finish() *Inbound {
	var sb strings.Builder
	for i := 1; i <= int(x.total); i++ {
		sb.WriteString(x.parts[byte(i)])
	}
	x.in.Text, x.in.Parts = sb.String(), int(x.total)
	return x.in
}

// sweep gives up on messages whose parts did not all arrive, and returns what is there.
func (a *assembler) sweep(now time.Time) []*Inbound {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []*Inbound
	for k, x := range a.m {
		if now.Sub(x.last) > partsWait {
			delete(a.m, k)
			in := x.finish()
			in.Missing = int(x.total) - len(x.parts)
			out = append(out, in)
		}
	}
	return out
}
