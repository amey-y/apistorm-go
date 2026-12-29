package hooks

import (
	"cmp"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apistorm/internal/contract"
	"apistorm/internal/convert"
	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/sms"
	"apistorm/internal/tmpl"
)

type Outcome struct {
	Value  string  `json:"value"`
	Weight float64 `json:"weight"`
}

// Report is a callback the mock sends after its reply, for example a delivery report.
type Report struct {
	Enabled  bool       `json:"enabled"`
	URL      string     `json:"url"` // template; nothing is sent when it is empty
	Method   string     `json:"method"`
	Headers  []model.KV `json:"headers"`
	Body     string     `json:"body"`
	DelayMs  int        `json:"delayMs"`
	JitterMs int        `json:"jitterMs"`
	Outcomes []Outcome  `json:"outcomes"` // {{outcome}} is one of them, chosen by weight
	ID       string     `json:"id"`       // path of the message id in the reply, for {{message.status}}
	// Via sends the message over this SMPP connection and takes the outcome from its delivery report, instead of choosing one.
	Via  string `json:"via,omitempty"`
	From string `json:"from,omitempty"` // templates, by default the fields from, to and text of the request
	To   string `json:"to,omitempty"`
	Text string `json:"text,omitempty"`
}

type Route struct {
	ID            string     `json:"id"`
	Enabled       *bool      `json:"enabled"`
	Name          string     `json:"name"`
	Method        string     `json:"method"`
	Path          string     `json:"path"`
	Status        int        `json:"status"`
	Headers       []model.KV `json:"headers"`
	Body          string     `json:"body"`
	DelayMs       int        `json:"delayMs"`
	RequestSchema any        `json:"requestSchema,omitempty"`
	Callback      *Report    `json:"callback,omitempty"`
}

type Mock struct {
	ID          string  `json:"id"`
	Rev         int64   `json:"rev,omitempty"`
	Name        string  `json:"name"`
	Port        int     `json:"port"`
	Host        string  `json:"host"`
	Enabled     *bool   `json:"enabled"`
	DelayMs     int     `json:"delayMs"`
	JitterMs    int     `json:"jitterMs"`
	ErrorRate   float64 `json:"errorRate"`
	ErrorStatus int     `json:"errorStatus"`
	RateLimit   float64 `json:"rateLimit"` // requests per second, then 429; 0 is unlimited
	Validate    *bool   `json:"validate"`
	CORS        *bool   `json:"cors"`
	Record      *bool   `json:"record"`
	PublicBase  string  `json:"publicBase"`
	Routes      []Route `json:"routes"`
	CreatedAt   string  `json:"createdAt"`
}

func yes(b *bool) bool { return b == nil || *b }

func (m *Mock) Check() error {
	if m.Name = strings.TrimSpace(m.Name); m.Name == "" {
		m.Name = "Mock server"
	}
	if m.Port < 1 || m.Port > 65535 {
		return model.Errf(400, "The port must be between 1 and 65535")
	}
	if m.ErrorRate < 0 || m.ErrorRate > 100 {
		return model.Errf(400, "The error rate must be between 0 and 100")
	}
	if m.ErrorStatus < 100 || m.ErrorStatus > 599 {
		m.ErrorStatus = 500
	}
	m.DelayMs, m.JitterMs, m.RateLimit = min(max(m.DelayMs, 0), 120_000), min(max(m.JitterMs, 0), 120_000), max(m.RateLimit, 0)
	if m.Routes == nil {
		m.Routes = []Route{}
	}
	for i := range m.Routes {
		r := &m.Routes[i]
		if r.ID == "" {
			r.ID = model.UUID()
		}
		if r.Method = strings.ToUpper(strings.TrimSpace(r.Method)); r.Method == "" {
			r.Method = "GET"
		}
		if r.Status == 0 {
			r.Status = 200
		}
		if r.Status < 200 || r.Status > 599 {
			return model.Errf(400, "%s %s: the status must be between 200 and 599", r.Method, r.Path)
		}
		if r.Headers == nil {
			r.Headers = []model.KV{}
		}
		if r.Path == "" || r.Path[0] != '/' {
			r.Path = "/" + r.Path
		}
		if c := r.Callback; c != nil && c.Method == "" {
			c.Method = "POST"
		}
	}
	return nil
}

func (m *Mock) Base() string {
	if m.PublicBase != "" {
		return strings.TrimSuffix(m.PublicBase, "/")
	}
	return fmt.Sprintf("http://localhost:%d", m.Port)
}

type compiled struct {
	*Route
	re      *regexp.Regexp
	names   []string
	literal int
}

var parameter = regexp.MustCompile(`\{(\w+)\}|:(\w+)|\*`)

func compile(r *Route) compiled {
	c := compiled{Route: r}
	var sb strings.Builder
	at := 0
	for _, m := range parameter.FindAllStringSubmatchIndex(r.Path, -1) {
		if r.Path[m[0]] == ':' && r.Path[m[0]-1] != '/' {
			continue // host:port or a time, not a parameter
		}
		sb.WriteString(regexp.QuoteMeta(r.Path[at:m[0]]))
		c.literal += m[0] - at
		at = m[1]
		switch {
		case m[2] >= 0:
			c.names = append(c.names, r.Path[m[2]:m[3]])
			sb.WriteString("([^/]+)")
		case m[4] >= 0:
			c.names = append(c.names, r.Path[m[4]:m[5]])
			sb.WriteString("([^/]+)")
		default:
			sb.WriteString(".*")
		}
	}
	sb.WriteString(regexp.QuoteMeta(strings.TrimSuffix(r.Path[at:], "/")))
	c.literal += len(r.Path) - at
	c.re = regexp.MustCompile("^" + sb.String() + "/?$")
	return c
}

// MockServer answers for one mock. The configuration can change while it runs.
type MockServer struct {
	hub *Hub
	cur atomic.Pointer[mockState]

	mu     sync.Mutex
	states map[string]string // message id -> last status, for status queries
	ids    []string
	window time.Time
	inWin  float64
	client *http.Client
	stop   chan struct{}
	once   sync.Once
	wg     sync.WaitGroup
	slots  chan struct{}
}

type mockState struct {
	Mock
	routes []compiled
}

func NewMock(h *Hub, m Mock) *MockServer {
	s := &MockServer{hub: h, states: map[string]string{}, stop: make(chan struct{}), slots: make(chan struct{}, 20_000),
		client: &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{MaxIdleConnsPerHost: 64, IdleConnTimeout: 30 * time.Second}}}
	s.Set(m)
	return s
}

func (s *MockServer) Set(m Mock) {
	st := &mockState{Mock: m}
	for i := range m.Routes {
		if yes(m.Routes[i].Enabled) {
			st.routes = append(st.routes, compile(&m.Routes[i]))
		}
	}
	slices.SortStableFunc(st.routes, func(a, b compiled) int { // the most exact path first
		if a.literal != b.literal {
			return b.literal - a.literal
		}
		return len(a.names) - len(b.names)
	})
	s.cur.Store(st)
}

// Close ends callbacks that were not sent yet.
func (s *MockServer) Close() {
	s.once.Do(func() { close(s.stop) })
	s.wg.Wait()
	s.client.CloseIdleConnections()
}

func (s *MockServer) limited(perSecond float64) bool {
	if perSecond <= 0 {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if now := time.Now(); now.Sub(s.window) >= time.Second {
		s.window, s.inWin = now, 0
	}
	s.inWin++
	return s.inWin > perSecond
}

func (s *MockServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	m := s.cur.Load()
	x, err := read(r, w)
	if err != nil {
		http.Error(w, "The body is too large", 413)
		return
	}
	var hit *Route
	for _, c := range m.routes {
		if c.Method != r.Method && c.Method != "ANY" && !(r.Method == "HEAD" && c.Method == "GET") {
			continue
		}
		if f := c.re.FindStringSubmatch(r.URL.Path); f != nil {
			hit, x.params = c.Route, map[string]string{}
			for i, n := range c.names {
				x.params[n] = f[i+1]
			}
			break
		}
	}
	if yes(m.CORS) {
		for _, k := range []string{"Origin", "Headers", "Methods"} {
			w.Header().Set("Access-Control-Allow-"+k, "*")
		}
	}
	status, body, note := 200, "", ""
	problem := func(code int, why, text string, kv ...any) {
		status, note = code, why
		w.Header().Set("Content-Type", "application/json")
		body = ojson.Pretty(ojson.Of(append([]any{"error", text}, kv...)...))
	}
	t := &tmpl.Ctx{Extra: s.variables(x, nil)}
	switch {
	case hit == nil && r.Method == "OPTIONS" && yes(m.CORS):
		status, note = 204, "CORS preflight"
	case hit == nil:
		known := []any{}
		for _, c := range m.routes {
			known = append(known, c.Method+" "+c.Path)
		}
		problem(404, "no matching route", "No mock route matches this request", "method", r.Method, "path", r.URL.Path, "routes", known)
	case s.limited(m.RateLimit):
		w.Header().Set("Retry-After", "1")
		problem(429, "rate limit", "Too many requests (rate limit of the mock)")
	case m.ErrorRate > 0 && rand.Float64()*100 < m.ErrorRate:
		problem(m.ErrorStatus, "injected error", "Injected error (error rate of the mock)", "status", m.ErrorStatus)
	default:
		if wrong := invalid(m, hit, x); len(wrong) > 0 {
			problem(400, "validation failed", "The request body does not match the schema", "details", wrong)
			break
		}
		status = hit.Status
		setHeaders(w, hit.Headers, t)
		body = t.Expand(hit.Body)
		s.report(hit.Callback, x, body)
	}
	if origin, _ := x.header(engine.OriginHeader); yes(m.Record) && origin != "run" {
		x.c.Bin, x.c.Mock = "mock-"+m.ID, &MockInfo{Status: status, Note: note}
		if hit != nil {
			x.c.Mock.Route = hit.Method + " " + hit.Path
		}
		s.hub.Save(x.c)
	}
	s.hub.Served(m.ID, status)
	delay := m.DelayMs
	if hit != nil && hit.DelayMs > 0 {
		delay = hit.DelayMs
	}
	if m.JitterMs > 0 {
		delay += rand.IntN(m.JitterMs + 1)
	}
	if !wait(r, delay) {
		return
	}
	w.WriteHeader(status)
	if r.Method != "HEAD" && status != 204 && status != 304 {
		_, _ = io.WriteString(w, body)
	}
}

func invalid(m *mockState, hit *Route, x *received) []any {
	if !yes(m.Validate) || hit.RequestSchema == nil || slices.Contains([]string{"GET", "HEAD", "DELETE"}, x.c.Method) {
		return nil
	}
	v := x.data()
	if _, isText := v.(string); isText && (x.raw == "" || x.raw[0] != '"') {
		return []any{"$ is not valid JSON"}
	}
	var out []any
	for _, e := range contract.Validate(hit.RequestSchema, v) {
		out = append(out, e)
	}
	return out
}

// variables adds {{sms.segments}}, {{sms.encoding}}, {{message.status}} and, for callbacks, {{outcome}} and {{reply.x}}.
func (s *MockServer) variables(x *received, more map[string]func(string) string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		if v, ok := x.variable(name); ok {
			return v, true
		}
		group, path, _ := strings.Cut(name, ".")
		if f := more[group]; f != nil {
			return f(path), true
		}
		switch name {
		case "sms.segments", "sms.encoding":
			text := ""
			for _, k := range []string{"text", "message", "content", "body", "msg"} {
				if v, _ := x.variable("request.body." + k); v != "" {
					text = v
					break
				}
			}
			if m := sms.Measure(text); name == "sms.segments" {
				return fmt.Sprint(m.Segments), true
			} else {
				return m.Encoding, true
			}
		case "message.status":
			s.mu.Lock()
			defer s.mu.Unlock()
			for _, id := range x.params {
				if st := s.states[id]; st != "" {
					return st, true
				}
			}
			return "UNKNOWN", true
		}
		return "", false
	}
}

func (s *MockServer) remember(id, status string) {
	if id == "" {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, known := s.states[id]; !known {
		if s.ids = append(s.ids, id); len(s.ids) > 20_000 {
			delete(s.states, s.ids[0])
			s.ids = s.ids[1:]
		}
	}
	s.states[id] = status
}

func choose(l []Outcome) string {
	sum := 0.0
	for _, o := range l {
		sum += max(o.Weight, 0)
	}
	at := rand.Float64() * sum
	for _, o := range l {
		if at -= max(o.Weight, 0); at < 0 {
			return o.Value
		}
	}
	return ""
}

// report sends the callback after its delay, without holding up the reply.
func (s *MockServer) report(c *Report, x *received, reply string) {
	if c == nil || !c.Enabled {
		return
	}
	var doc any
	if v, err := ojson.Parse([]byte(reply)); err == nil {
		doc = v
	}
	fromReply := func(p string) string {
		if v, ok := ojson.Lookup(doc, p); ok && v != nil {
			return ojson.String(v)
		}
		return ""
	}
	outcome := choose(c.Outcomes)
	id := ""
	if c.ID != "" {
		id = fromReply(c.ID)
		s.remember(id, "ACCEPTED")
	}
	t := &tmpl.Ctx{Extra: s.variables(x, map[string]func(string) string{"reply": fromReply, "outcome": func(string) string { return outcome }})}
	addr := strings.TrimSpace(t.Expand(c.URL))
	if u, err := url.Parse(addr); addr != "" && (err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https") {
		s.hub.Fail("callback of the mock", fmt.Errorf("%q is not an http address", addr))
		return
	}
	from, to, text := "", "", ""
	if c.Via != "" {
		from, to, text = t.Expand(cmp.Or(c.From, "{{request.body.from}}")), t.Expand(cmp.Or(c.To, "{{request.body.to}}")), t.Expand(cmp.Or(c.Text, "{{request.body.text}}"))
	}
	h := http.Header{}
	for _, k := range model.Enabled(c.Headers) {
		h.Set(k.Key, t.Expand(string(k.Value)))
	}
	delay := time.Duration(c.DelayMs) * time.Millisecond
	if c.JitterMs > 0 {
		delay += time.Duration(rand.IntN(c.JitterMs+1)) * time.Millisecond
	}
	select {
	case s.slots <- struct{}{}:
	default:
		s.hub.Fail("callback of the mock", fmt.Errorf("too many callbacks are waiting"))
		return
	}
	s.wg.Go(func() {
		defer func() { <-s.slots }()
		if c.Via != "" {
			got := make(chan string, 1)
			s.hub.Forward(c.Via, from, to, text, func(state string) { got <- state })
			select {
			case <-s.stop:
				return
			case outcome = <-got:
			}
		} else {
			w := time.NewTimer(delay)
			defer w.Stop()
			select {
			case <-s.stop:
				return
			case <-w.C:
			}
		}
		s.remember(id, outcome)
		if addr == "" {
			return
		}
		q, err := http.NewRequest(c.Method, addr, strings.NewReader(t.Expand(c.Body)))
		if err == nil {
			q.Header = h
			var res *http.Response
			if res, err = s.client.Do(q); err == nil {
				_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, 1<<20))
				res.Body.Close()
				if res.StatusCode >= 400 {
					err = fmt.Errorf("%s answered %d", addr, res.StatusCode)
				}
			}
		}
		if err != nil {
			s.hub.Fail("callback of the mock", err)
		}
	})
}

/* ----------------------------------------------------------------- content */

// FromOpenAPI creates a route per operation that answers with the example or a generated sample.
func FromOpenAPI(doc any) (name string, routes []Route) {
	spec := convert.NewSpec(doc)
	base := ""
	if u, err := url.Parse(spec.BaseURL()); err == nil {
		base = strings.TrimSuffix(u.Path, "/")
	}
	if info, isObject := spec.Doc.V("info").(*ojson.Object); isObject {
		name = ojson.String(info.V("title"))
	}
	for _, op := range spec.Operations() {
		r := Route{ID: model.UUID(), Enabled: model.Bool(true), Method: op.Method, Path: base + op.Path, Status: 200, Headers: []model.KV{}, Name: ojson.String(op.Op.V("summary"))}
		if op.Op.V("summary") == nil {
			r.Name = ""
			if id := op.Op.V("operationId"); id != nil {
				r.Name = ojson.String(id)
			}
		}
		if body, kind, status := spec.Reply(op); status > 0 {
			r.Status, r.Body = status, body
			if body != "" {
				r.Headers = append(r.Headers, model.Pair("Content-Type", kind))
			}
		}
		if schema := spec.RequestSchema(op); schema != nil {
			r.RequestSchema = schema
		}
		routes = append(routes, r)
	}
	return name, routes
}

const smsSchema = `{"type":"object","required":["to","text"],"properties":{"to":{"type":"string","pattern":"^\\+?[0-9]{8,15}$"},"from":{"type":"string","maxLength":15},"text":{"type":"string","minLength":1,"maxLength":1600},"callbackUrl":{"type":"string"},"reference":{"type":"string"}}}`

// SMS is a small message service: sending, bulk sending, status and balance, with delivery reports to the callbackUrl of the request.
func SMS(port int) Mock {
	schema, _ := ojson.Parse([]byte(smsSchema))
	json := func() []model.KV { return []model.KV{model.Pair("Content-Type", "application/json")} }
	outcomes := []Outcome{{"DELIVRD", 90}, {"UNDELIV", 5}, {"EXPIRED", 3}, {"REJECTD", 2}}
	return Mock{Name: "Mock SMS API", Port: port, DelayMs: 20, JitterMs: 30, ErrorStatus: 500, Routes: []Route{
		{Name: "Send a message", Method: "POST", Path: "/v1/messages", Status: 202, Headers: json(), RequestSchema: schema,
			Body: `{"messageId": "{{$uuid}}", "status": "ACCEPTED", "to": "{{request.body.to}}", "segments": {{sms.segments}}, "encoding": "{{sms.encoding}}", "reference": "{{request.body.reference}}", "acceptedAt": "{{$isoTimestamp}}"}`,
			Callback: &Report{Enabled: true, URL: "{{request.body.callbackUrl}}", Method: "POST", Headers: json(), DelayMs: 500, JitterMs: 1500, Outcomes: outcomes, ID: "messageId",
				Body: `{"messageId": "{{reply.messageId}}", "status": "{{outcome}}", "to": "{{reply.to}}", "reference": "{{reply.reference}}", "segments": {{reply.segments}}, "doneAt": "{{$isoTimestamp}}"}`}},
		{Name: "Status of a message", Method: "GET", Path: "/v1/messages/{id}", Status: 200, Headers: json(), Body: `{"messageId": "{{request.params.id}}", "status": "{{message.status}}"}`},
		{Name: "Balance", Method: "GET", Path: "/v1/balance", Status: 200, Headers: json(), Body: `{"balance": 1000.00, "currency": "EUR"}`},
	}}
}
