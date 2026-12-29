package hooks

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

type sink struct {
	mu   sync.Mutex
	list []*Capture
}

func (s *sink) add(c *Capture) { s.mu.Lock(); s.list = append(s.list, c); s.mu.Unlock() }
func (s *sink) all() []*Capture {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*Capture{}, s.list...)
}

func receiver(t *testing.T) (*Hub, *sink, string) {
	h, k := NewHub(), &sink{}
	h.Save = k.add
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { h.Receive(w, r, "", "") }))
	t.Cleanup(func() { srv.Close(); h.Close() })
	return h, k, srv.URL
}

func post(t *testing.T, url, kind, body string, hdr ...string) (int, string, http.Header) {
	t.Helper()
	r, _ := http.NewRequest("POST", url, strings.NewReader(body))
	r.Header.Set("Content-Type", kind)
	for i := 0; i < len(hdr); i += 2 {
		r.Header.Set(hdr[i], hdr[i+1])
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res.StatusCode, string(b), res.Header
}

type waiter struct{ got, missed chan string }

func (h *Hub) wait(id, run string, timeout time.Duration) waiter {
	w := waiter{make(chan string, 5), make(chan string, 5)}
	h.Wait(id, run, time.Now(), timeout, func(c *Capture, d time.Duration) { w.got <- c.CBStatus + "|" + c.Matched }, func() { w.missed <- id })
	return w
}

func want(t *testing.T, ch chan string, v string) {
	t.Helper()
	select {
	case x := <-ch:
		if x != v {
			t.Errorf("got %q, want %q", x, v)
		}
	case <-time.After(3 * time.Second):
		t.Errorf("no event, want %q", v)
	}
}

func TestMatching(t *testing.T) {
	h, k, base := receiver(t)
	b := NewBin("dlr")
	b.Correlation, b.Status = Field{"json", "$.data.messageId"}, Field{"json", "$.data.status"}
	h.SetBin(b)

	id := model.UUID()
	w := h.wait(id, "", time.Minute)
	post(t, base+"/cb/dlr/"+strings.ToUpper(id), "application/json", `{"data":{"status":"DELIVRD"}}`)
	want(t, w.got, "DELIVRD|"+id)
	if l := k.all(); len(l) != 1 || l[0].Matched != id || l[0].Bin != "dlr" {
		t.Errorf("not recorded: %+v", l)
	}
	// the request itself contains the id, but is not its own callback
	id = model.UUID()
	w = h.wait(id, "", 300*time.Millisecond)
	post(t, base+"/cb/dlr/"+id, "text/plain", "", engine.OriginHeader, "send")
	want(t, w.missed, id)

	// numeric ids, before and after the request starts to wait
	w = h.wait("9007199254740993", "", time.Minute)
	post(t, base+"/cb/dlr", "application/json", `{"data":{"messageId":9007199254740993,"status":"UNDELIV"}}`)
	want(t, w.got, "UNDELIV|9007199254740993")
	post(t, base+"/cb/dlr", "application/json", `{"data":{"messageId":"early-1","status":"DELIVRD"}}`)
	want(t, h.wait("early-1", "", time.Minute).got, "DELIVRD|early-1")

	// the same id twice: the first one can never be matched
	first, second := h.wait("twice", "", time.Minute), h.wait("twice", "", time.Minute)
	want(t, first.missed, "twice")
	h.Cancel("twice")
	want(t, second.missed, "twice")

	// callbacks of a load test are not recorded
	n := len(k.all())
	w = h.wait("run-msg", "run1", time.Minute)
	post(t, base+"/cb/dlr", "application/json", `{"data":{"messageId":"run-msg","status":"DELIVRD"}}`)
	want(t, w.got, "DELIVRD|run-msg")
	w = h.wait("run-msg-2", "run1", time.Minute)
	h.Untrack("run1")
	want(t, w.missed, "run-msg-2")
	if len(k.all()) != n {
		t.Error("a callback of a load test was recorded")
	}
}

func TestFieldsAndTemplates(t *testing.T) {
	h, k, base := receiver(t)
	b := NewBin("t")
	b.Response = Reply{Status: 201, Headers: []model.KV{model.Pair("X-Echo", "{{request.query.a}}")}, Body: `{"to":"{{request.body.to}}","h":"{{request.headers.x-one}}","m":"{{request.method}} {{request.path}}","none":"{{request.body.zz}}"}`}
	h.SetBin(b)
	code, body, hdr := post(t, base+"/cb/t/x?a=1", "application/x-www-form-urlencoded", "to=%2B49151&s=D", "X-One", "eins")
	if code != 201 || body != `{"to":"+49151","h":"eins","m":"POST /cb/t/x","none":""}` || hdr.Get("X-Echo") != "1" {
		t.Errorf("%d %s %s", code, body, hdr.Get("X-Echo"))
	}
	for _, x := range []struct {
		f         Field
		body, out string
	}{{Field{"form", "s"}, "s=D&x=1", "D"}, {Field{"query", "q"}, "", "7"}, {Field{"header", "x-one"}, "", "eins"}, {Field{"regex", `stat:(\w+)`}, "id:1 stat:DELIVRD err:0", "DELIVRD"}, {Field{"json", "$.a[0]"}, `{"a":[5]}`, "5"}} {
		y := *b
		y.Status = x.f
		h.SetBin(&y)
		post(t, base+"/cb/t?q=7", "application/x-www-form-urlencoded", x.body, "X-One", "eins")
		l := k.all()
		if got := l[len(l)-1].CBStatus; got != x.out {
			t.Errorf("%+v: %q, want %q", x.f, got, x.out)
		}
	}
	if (&Bin{ID: "a/b"}).Check() == nil || (&Bin{ID: "a", Status: Field{"regex", "("}}).Check() == nil {
		t.Error("a wrong bin was accepted")
	}
	// strangers cannot create bins without limit
	for i := range maxBins + 20 {
		h.Ensure(fmt.Sprint("n", i))
	}
	if n := len(h.Bins()); n > maxBins {
		t.Error(n, "bins")
	}
}

func TestMockSMS(t *testing.T) {
	h, _, base := receiver(t)
	b := NewBin("dlr")
	b.Correlation, b.Status = Field{"json", "$.messageId"}, Field{"json", "$.status"}
	h.SetBin(b)
	m := SMS(7100)
	m.ID, m.DelayMs, m.JitterMs = "m1", 0, 0
	if err := m.Check(); err != nil {
		t.Fatal(err)
	}
	m.Routes[0].Callback.DelayMs, m.Routes[0].Callback.JitterMs, m.Routes[0].Callback.Outcomes = 50, 0, []Outcome{{"UNDELIV", 1}}
	s := NewMock(h, m)
	srv := httptest.NewServer(s)
	defer srv.Close()
	defer s.Close()
	send := func(text string) (int, *ojson.Object) {
		code, body, _ := post(t, srv.URL+"/v1/messages", "application/json", ojson.Compact(ojson.Of("to", "+4915112345678", "text", text, "reference", "r-1", "callbackUrl", base+"/cb/dlr/x")))
		v, err := ojson.Parse([]byte(body))
		if err != nil {
			t.Fatal(err, body)
		}
		return code, v.(*ojson.Object)
	}
	code, r := send(strings.Repeat("a", 161))
	id := ojson.String(r.V("messageId"))
	if code != 202 || fmt.Sprint(r.V("segments")) != "2" || r.V("encoding") != "GSM-7" || r.V("reference") != "r-1" {
		t.Error(code, ojson.Compact(r))
	}
	status := func() string {
		res, err := http.Get(srv.URL + "/v1/messages/" + id)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		b, _ := io.ReadAll(res.Body)
		return string(b)
	}
	if x := status(); !strings.Contains(x, "ACCEPTED") {
		t.Error(x)
	}
	want(t, h.wait(id, "", 3*time.Second).got, "UNDELIV|"+id)
	if x := status(); !strings.Contains(x, "UNDELIV") {
		t.Error(x)
	}
	if code, _, _ := post(t, srv.URL+"/v1/messages", "application/json", `{"to":"12","text":"x"}`); code != 400 {
		t.Error("a wrong number was accepted:", code)
	}
	if code, _, _ := post(t, srv.URL+"/nothing", "application/json", `{}`); code != 404 {
		t.Error(code)
	}
	m.RateLimit = 3
	s.Set(m)
	limited := 0
	for range 10 {
		if code, _ := send("x"); code == 429 {
			limited++
		}
	}
	if limited < 4 || limited > 7 {
		t.Error("limited:", limited)
	}
	m.RateLimit, m.ErrorRate, m.ErrorStatus = 0, 100, 503
	s.Set(m)
	if code, _ := send("x"); code != 503 {
		t.Error(code)
	}
}

func TestRoutes(t *testing.T) {
	for _, x := range []struct{ path, url, params string }{
		{"/a/{id}/b", "/a/7/b", "map[id:7]"}, {"/a/:id", "/a/x%20y/", "map[id:x y]"}, {"/files/*", "/files/a/b", "map[]"}, {"/v1/x:send", "/v1/x:send", "map[]"}, {"/", "/", "map[]"},
	} {
		c := compile(&Route{Path: x.path})
		r := httptest.NewRequest("GET", x.url, nil)
		m := c.re.FindStringSubmatch(r.URL.Path)
		if m == nil {
			t.Errorf("%s does not match %s", x.path, x.url)
			continue
		}
		p := map[string]string{}
		for i, n := range c.names {
			p[n] = m[i+1]
		}
		if fmt.Sprint(p) != x.params {
			t.Errorf("%s: %v", x.path, p)
		}
	}
	doc, err := ojson.Parse([]byte(`{"openapi":"3.0.0","info":{"title":"Shop"},"servers":[{"url":"https://x.test/api"}],"paths":{"/items/{id}":{"get":{"summary":"One","responses":{"200":{"content":{"application/json":{"example":{"id":1}}}}}}},"/items":{"post":{"requestBody":{"content":{"application/json":{"schema":{"type":"object","required":["name"],"properties":{"name":{"type":"string"}}}}}},"responses":{"201":{"description":"ok"}}}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	name, routes := FromOpenAPI(doc)
	m := Mock{ID: "x", Name: name, Port: 1, Routes: routes}
	if err := m.Check(); err != nil || name != "Shop" || len(routes) != 2 || m.Routes[0].Path != "/api/items/{id}" {
		t.Fatal(err, name, routes)
	}
	h := NewHub()
	defer h.Close()
	k := &sink{}
	h.Save = k.add
	s := NewMock(h, m)
	defer s.Close()
	srv := httptest.NewServer(s)
	defer srv.Close()
	res, err := http.Get(srv.URL + "/api/items/5")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if v, _ := ojson.Parse(b); res.StatusCode != 200 || ojson.Compact(v) != `{"id":1}` {
		t.Error(res.StatusCode, string(b))
	}
	if code, body, _ := post(t, srv.URL+"/api/items", "application/json", `{}`); code != 400 || !strings.Contains(body, "name") {
		t.Error(code, body)
	}
	if code, _, _ := post(t, srv.URL+"/api/items", "application/json", `{"name":"n"}`); code != 201 {
		t.Error(code)
	}
	if l := k.all(); len(l) != 3 || l[1].Mock == nil || l[1].Mock.Status != 400 || l[1].Bin != "mock-x" {
		t.Errorf("%d recorded", len(l))
	}
}

func TestPorts(t *testing.T) {
	p := NewPorts()
	hello := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "hello") })
	// below the range that the system hands out: other tests running now must not get this number
	n := 0
	for try := 20000 + os.Getpid()%9000; n == 0 && try < 30000; try++ {
		if p.Open("a", "", try, hello) == nil {
			n = p.Port("a")
		}
	}
	if n == 0 {
		t.Fatal("no free port")
	}
	if err := p.Open("b", "", n, hello); err == nil || !strings.Contains(err.Error(), "in use") {
		t.Error("the port was used twice:", err)
	}
	if on, why := p.State("b"); on || why == "" {
		t.Error("no reason is shown")
	}
	p.Close("a")
	if err := p.Open("b", "", n, hello); err != nil {
		t.Error(err)
	}
	p.CloseAll()
	if _, err := http.Get(fmt.Sprintf("http://127.0.0.1:%d", n)); err == nil {
		t.Error("the port is still open")
	}
}
