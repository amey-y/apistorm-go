// Package hooks receives callbacks (webhooks, delivery reports), matches them with requests and runs mock servers.
package hooks

import (
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/tmpl"
)

// Field says where a value is in a received callback.
type Field struct {
	From string `json:"from"` // json, form, query, header or regex
	Path string `json:"path"`
}

type Reply struct {
	Status  int        `json:"status"`
	Headers []model.KV `json:"headers"`
	Body    string     `json:"body"`
	DelayMs int        `json:"delayMs"`
}

// Bin is one address that records what it receives.
type Bin struct {
	ID          string `json:"id"`
	Name        string `json:"name"`
	Response    Reply  `json:"response"`
	MaxItems    int    `json:"maxItems"`
	Correlation Field  `json:"correlation"`
	Status      Field  `json:"status"`
	CreatedAt   string `json:"createdAt"`
}

func NewBin(id string) *Bin {
	return &Bin{ID: id, Name: id, MaxItems: 200, CreatedAt: time.Now().UTC().Format(time.RFC3339), Response: Reply{Status: 200, Headers: []model.KV{model.Pair("Content-Type", "application/json")}, Body: `{"received": true, "id": "{{$uuid}}"}`}}
}

var binID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

func (b *Bin) Check() error {
	if !binID.MatchString(b.ID) {
		return model.Errf(400, "The id of a bin may contain letters, digits, - _ and . only")
	}
	if b.Name == "" {
		b.Name = b.ID
	}
	if b.Response.Status < 100 || b.Response.Status > 599 {
		b.Response.Status = 200
	}
	b.MaxItems = min(max(b.MaxItems, 1), 100_000)
	b.Response.DelayMs = min(max(b.Response.DelayMs, 0), 120_000)
	for _, f := range []Field{b.Correlation, b.Status} {
		if f.From == "regex" {
			if _, err := regexp.Compile(f.Path); err != nil {
				return model.Errf(400, "Invalid regular expression: %v", err)
			}
		}
	}
	return nil
}

type MockInfo struct {
	Route  string `json:"route"`
	Status int    `json:"status"`
	Note   string `json:"note,omitempty"`
}

type Capture struct {
	ID        string            `json:"id"`
	Bin       string            `json:"bin"`
	At        time.Time         `json:"at"`
	Method    string            `json:"method"`
	Path      string            `json:"path"`
	Query     map[string]string `json:"query"`
	Headers   [][2]string       `json:"headers,omitempty"`
	Body      string            `json:"body,omitempty"`
	Size      int               `json:"size"`
	IP        string            `json:"ip"`
	Port      int               `json:"port"`
	Listener  string            `json:"listener,omitempty"`
	CBStatus  string            `json:"cbStatus,omitempty"`
	Value     string            `json:"correlationValue,omitempty"`
	Matched   string            `json:"matchedRequestId,omitempty"`
	LatencyMs float64           `json:"latencyMs,omitempty"`
	Mock      *MockInfo         `json:"mock,omitempty"`
}

type waiting struct {
	run      string
	sentAt   time.Time
	deadline time.Time
	match    func(*Capture, time.Duration)
	missed   func()
}

type early struct {
	c       *Capture
	unsaved bool // recorded later when no request claims it
}

// Hub is safe for concurrent use.
type Hub struct {
	Save    func(*Capture) // records a callback
	Created func(*Bin)     // a bin was created by a request to an unknown address
	// for statistics: a callback was answered, a mock served a request
	Received func(status int)
	Served   func(mock string, status int)
	Fail     func(where string, err error)
	// Forward sends a message of a mock over an SMPP connection. done gets the state of the delivery report, or why there is none.
	Forward func(connection, from, to, text string, done func(state string))

	mu      sync.Mutex
	bins    map[string]*Bin
	pending map[string]*waiting
	recent  map[string]early // arrived before the request that waits for them
	order   []string
	runs    map[string]int // load tests with waiting requests
	stop    chan struct{}
	once    sync.Once
}

func NewHub() *Hub {
	h := &Hub{Save: func(*Capture) {}, Created: func(*Bin) {}, Fail: func(string, error) {}, Received: func(int) {}, Served: func(string, int) {}, Forward: func(_, _, _, _ string, done func(string)) { done("REJECTD") }, bins: map[string]*Bin{"default": NewBin("default")}, pending: map[string]*waiting{}, recent: map[string]early{}, runs: map[string]int{}, stop: make(chan struct{})}
	h.bins["default"].Name = "Default"
	go func() {
		t := time.NewTicker(100 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-h.stop:
				return
			case <-t.C:
				h.sweep(time.Now())
			}
		}
	}()
	return h
}

func (h *Hub) Close() { h.once.Do(func() { close(h.stop) }) }

const maxBins = 500 // a public receiver must not grow without limit

func (h *Hub) SetBin(b *Bin) { h.mu.Lock(); h.bins[b.ID] = b; h.mu.Unlock() }

func (h *Hub) RemoveBin(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.bins, id)
	if id == "default" {
		h.bins[id] = NewBin(id)
		h.bins[id].Name = "Default"
	}
}

func (h *Hub) Bin(id string) *Bin {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.bins[id]
}

func (h *Hub) Bins() []*Bin {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]*Bin, 0, len(h.bins))
	for _, b := range h.bins {
		out = append(out, b)
	}
	return out
}

// Ensure returns the bin and creates it when it is new.
func (h *Hub) Ensure(id string) *Bin {
	h.mu.Lock()
	b := h.bins[id]
	if b != nil || len(h.bins) >= maxBins {
		if b == nil {
			b = h.bins["default"]
		}
		h.mu.Unlock()
		return b
	}
	b = NewBin(id)
	h.bins[id] = b
	h.mu.Unlock()
	h.Created(b)
	return b
}

/* ------------------------------------------------------------ correlation */

var (
	uuids = regexp.MustCompile(`(?i)[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)
	oneID = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
)

// key makes UUIDs independent of upper and lower case; other ids are compared exactly.
func key(id string) string {
	if oneID.MatchString(id) {
		return strings.ToLower(id)
	}
	return id
}

// Wait calls match when a callback with the id arrives, or missed after the timeout.
func (h *Hub) Wait(id, run string, sentAt time.Time, timeout time.Duration, match func(*Capture, time.Duration), missed func()) {
	k := key(id)
	h.mu.Lock()
	if e, known := h.recent[k]; known {
		// a delivery report can be faster than the reply that contains its id
		delete(h.recent, k)
		h.mu.Unlock()
		c := *e.c
		d := max(c.At.Sub(sentAt), 0)
		c.Matched, c.LatencyMs = k, millis(d)
		if e.unsaved && run == "" {
			h.Save(&c)
		}
		match(&c, d)
		return
	}
	old := h.pending[k]
	h.pending[k] = &waiting{run, sentAt, time.Now().Add(timeout), match, missed}
	if run != "" {
		h.runs[run]++
	}
	if old != nil {
		h.left(old)
	}
	h.mu.Unlock()
	if old != nil { // the same id twice: only one of them can be matched
		old.missed()
	}
}

func (h *Hub) left(w *waiting) {
	if w.run != "" {
		if h.runs[w.run]--; h.runs[w.run] <= 0 {
			delete(h.runs, w.run)
		}
	}
}

// Track makes the hub usable for load tests.
func (h *Hub) Track(id, run string, sentAt time.Time, timeout time.Duration, match func(load.Callback, time.Duration), missed func()) {
	h.Wait(id, run, sentAt, timeout, func(c *Capture, d time.Duration) {
		match(load.Callback{Method: c.Method, Path: c.Path, Body: c.Body, Status: c.CBStatus}, d)
	}, missed)
}

func (h *Hub) remove(which func(id string, w *waiting) bool) {
	var gone []*waiting
	h.mu.Lock()
	for id, w := range h.pending {
		if which(id, w) {
			delete(h.pending, id)
			h.left(w)
			gone = append(gone, w)
		}
	}
	h.mu.Unlock()
	for _, w := range gone {
		w.missed()
	}
}

func (h *Hub) Untrack(run string) { h.remove(func(_ string, w *waiting) bool { return w.run == run }) }

func (h *Hub) Cancel(id string) {
	k := key(id)
	h.remove(func(x string, _ *waiting) bool { return x == k })
}

func (h *Hub) sweep(now time.Time) {
	h.remove(func(_ string, w *waiting) bool { return now.After(w.deadline) })
	var save []*Capture
	h.mu.Lock()
	for k, e := range h.recent {
		age := now.Sub(e.c.At)
		if e.unsaved && age > 3*time.Second {
			e.unsaved = false
			h.recent[k] = e
			save = append(save, e.c)
		}
		if age > 5*time.Minute {
			delete(h.recent, k)
		}
	}
	h.mu.Unlock()
	for _, c := range save {
		h.Save(c)
	}
}

func (h *Hub) take(k string) *waiting {
	w := h.pending[k]
	if w != nil {
		delete(h.pending, k)
		h.left(w)
	}
	return w
}

func (h *Hub) find(texts ...string) (string, *waiting) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.pending) == 0 {
		return "", nil
	}
	for _, t := range texts {
		for _, m := range uuids.FindAllString(t, 1000) {
			k := strings.ToLower(m)
			if w := h.take(k); w != nil {
				return k, w
			}
		}
	}
	return "", nil
}

/* --------------------------------------------------------------- receiving */

const (
	maxBody = 10 << 20
	keep    = 256 << 10
)

// received is a request to the receiver or a mock, with everything templates can use.
type received struct {
	c      *Capture
	raw    string // the whole body
	kind   string // content type
	params map[string]string
	parsed bool
	body   any
}

func read(r *http.Request, w http.ResponseWriter) (*received, error) {
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		return nil, err
	}
	c := &Capture{ID: model.UUID(), At: time.Now(), Method: r.Method, Path: r.URL.Path, Query: map[string]string{}, Size: len(b), Body: strings.ToValidUTF8(string(b[:min(len(b), keep)]), "\uFFFD")}
	for k, v := range r.URL.Query() {
		c.Query[k] = v[len(v)-1]
	}
	c.Headers = append(c.Headers, [2]string{"Host", r.Host})
	for k, l := range r.Header {
		for _, v := range l {
			c.Headers = append(c.Headers, [2]string{k, v})
		}
	}
	c.IP, _, _ = net.SplitHostPort(r.RemoteAddr)
	if a, isAddr := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); isAddr {
		c.Port = a.Port
	}
	return &received{c: c, raw: string(b), kind: r.Header.Get("Content-Type")}, nil
}

func (x *received) header(name string) (string, bool) {
	for _, h := range x.c.Headers {
		if strings.EqualFold(h[0], name) {
			return h[1], true
		}
	}
	return "", false
}

// data is the body as JSON or form fields, else the text.
func (x *received) data() any {
	if x.parsed {
		return x.body
	}
	x.parsed, x.body = true, x.raw
	if v, err := ojson.Parse([]byte(x.raw)); err == nil {
		x.body = v
	} else if t, _, _ := mime.ParseMediaType(x.kind); t == "application/x-www-form-urlencoded" {
		if q, err := url.ParseQuery(x.raw); err == nil {
			o := ojson.New()
			for k, v := range q {
				o.Set(k, v[len(v)-1])
			}
			x.body = o
		}
	}
	return x.body
}

func (x *received) pick(f Field) string {
	if f.Path == "" {
		return ""
	}
	switch f.From {
	case "query":
		return x.c.Query[f.Path]
	case "header":
		v, _ := x.header(f.Path)
		return v
	case "form":
		q, _ := url.ParseQuery(x.raw)
		return q.Get(f.Path)
	case "regex":
		re, err := regexp.Compile(f.Path)
		if err != nil {
			return ""
		}
		if m := re.FindStringSubmatch(x.raw); len(m) > 1 {
			return m[1]
		} else if m != nil {
			return m[0]
		}
		return ""
	}
	v, _ := ojson.Lookup(x.data(), f.Path)
	if l, isList := v.([]any); isList && len(l) > 0 {
		v = l[0]
	}
	switch v.(type) {
	case nil, []any, *ojson.Object:
		return ""
	}
	return ojson.String(v)
}

// variable answers {{request.body.to}}, {{request.query.x}}, {{request.params.id}} and so on.
func (x *received) variable(name string) (string, bool) {
	rest, isRequest := strings.CutPrefix(name, "request.")
	if !isRequest {
		return "", false
	}
	part, path, _ := strings.Cut(rest, ".")
	some := func(v string, ok bool) (string, bool) { return v, true || ok } // missing values are empty
	switch part {
	case "method":
		return x.c.Method, true
	case "path":
		return x.c.Path, true
	case "query":
		return some(x.c.Query[path], true)
	case "params":
		return some(x.params[path], true)
	case "headers":
		return some(x.header(path))
	case "body":
		if path == "" {
			return x.raw, true
		}
		v, ok := ojson.Lookup(x.data(), path)
		if !ok || v == nil {
			return "", true
		}
		return ojson.String(v), true
	}
	return "", false
}

func millis(d time.Duration) float64 {
	return float64(d.Round(10*time.Microsecond)) / float64(time.Millisecond)
}

func setHeaders(w http.ResponseWriter, list []model.KV, x *tmpl.Ctx) {
	for _, k := range model.Enabled(list) {
		w.Header().Set(k.Key, x.Expand(string(k.Value)))
	}
}

func wait(r *http.Request, ms int) bool {
	if ms <= 0 {
		return true
	}
	t := time.NewTimer(time.Duration(ms) * time.Millisecond)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-r.Context().Done():
		return false
	}
}

// Receive answers a callback. Paths other than /cb/<bin>/... go to the bin of the listener, if it has one.
func (h *Hub) Receive(w http.ResponseWriter, r *http.Request, bin, listener string) {
	if rest, routed := strings.CutPrefix(r.URL.Path, "/cb/"); routed && rest != "" {
		bin, _, _ = strings.Cut(rest, "/")
	}
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if bin == "" {
		fmt.Fprint(w, "ApiStorm callback receiver.\nSend callbacks to /cb/<bin>/<anything>\n")
		return
	}
	if !binID.MatchString(bin) {
		http.Error(w, "The id of a bin may contain letters, digits, - _ and . only", 400)
		return
	}
	x, err := read(r, w)
	if err != nil {
		http.Error(w, "The body is too large", 413)
		return
	}
	b := h.Ensure(bin)
	c := x.c
	c.Bin, c.Listener = b.ID, listener
	origin, own := x.header(engine.OriginHeader)
	c.CBStatus = x.pick(b.Status)
	store := origin != "run" // load on a bin would flood it
	if !own {
		texts := []string{r.URL.RequestURI(), x.raw[:min(len(x.raw), 64<<10)]}
		for _, k := range c.Headers {
			texts = append(texts, k[1])
		}
		id, m := h.find(texts...)
		if v := x.pick(b.Correlation); v != "" {
			c.Value = key(v)
			if m == nil {
				h.mu.Lock()
				if m = h.take(c.Value); m != nil {
					id = c.Value
				} else {
					busy := len(h.runs) > 0 // probably of a load test whose reply is still on its way
					h.recent[c.Value] = early{c, busy}
					store = store && !busy
					if h.order = append(h.order, c.Value); len(h.order) > 50_000 {
						delete(h.recent, h.order[0])
						h.order = h.order[1:]
					}
				}
				h.mu.Unlock()
			}
		}
		if m != nil {
			d := max(c.At.Sub(m.sentAt), 0)
			y := *c
			c = &y
			c.Matched, c.LatencyMs = id, millis(d)
			store = store && m.run == ""
			m.match(c, d)
		}
	}
	if store {
		h.Save(c)
	}
	h.Received(b.Response.Status)
	if !wait(r, b.Response.DelayMs) {
		return
	}
	t := &tmpl.Ctx{RequestID: c.Matched, Extra: x.variable}
	setHeaders(w, b.Response.Headers, t)
	w.Header().Set("X-ApiStorm-Capture", c.ID)
	w.WriteHeader(b.Response.Status)
	if r.Method != "HEAD" {
		_, _ = io.WriteString(w, t.Expand(b.Response.Body))
	}
}
