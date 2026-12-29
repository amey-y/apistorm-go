package server

import (
	"encoding/xml"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"apistorm/internal/ojson"
	"apistorm/internal/store"
)

// until waits for something that happens in the background.
func (c *tc) until(what string, fn func() bool) {
	c.t.Helper()
	for end := time.Now().Add(8 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		if fn() {
			return
		}
	}
	c.t.Fatal("this did not happen: " + what)
}

func (c *tc) sms(delay int) (mock obj, col any) {
	out := c.do(200, "POST", "/api/mocks/sms", ojson.Of("port", freePort(c.t)))
	mock = at(out, "mock").(obj)
	routes := mock.V("routes").([]any)
	routes[0].(obj).V("callback").(obj).Set("delayMs", delay)
	routes[0].(obj).V("callback").(obj).Set("jitterMs", 0)
	routes[0].(obj).V("callback").(obj).Set("outcomes", []any{ojson.Of("value", "DELIVRD", "weight", 1)})
	c.do(200, "PUT", "/api/mocks/"+ojson.String(mock.V("id")), ojson.Of("routes", routes, "delayMs", 0, "jitterMs", 0))
	for _, x := range at(c.do(200, "GET", "/api/workspace", nil), "collections").([]any) {
		if at(x, "name") == "SMS API" {
			col = x
		}
	}
	return mock, col
}

func freePort(t *testing.T) int {
	s := httptest.NewServer(nil)
	defer s.Close()
	var n int
	if _, err := fmt.Sscanf(s.URL, "http://127.0.0.1:%d", &n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestSendWithDeliveryReport(t *testing.T) {
	c := start(t, Config{})
	ev := c.listen()
	mock, col := c.sms(50)
	c.eq("running", mock.V("running"), true)
	req := at(col, "requests[0]").(obj)
	out := c.do(200, "POST", "/api/send", ojson.Of("request", req, "collectionId", at(col, "id"), "clientId", "tab1"))
	c.eq("status", at(out, "response.status"), 202)
	c.eq("waiting", at(out, "waitingForCallback"), true)
	d := ev.wait(t, "callback-matched")
	c.eq("same request", at(d, "requestId"), at(out, "requestId"))
	c.eq("client", at(d, "clientId"), "tab1")
	c.eq("status", at(d, "capture.cbStatus"), "DELIVRD")
	items := c.do(200, "GET", "/api/bins/dlr/items", nil).([]any)
	c.eq("recorded", len(items), 1)
	c.eq("no contents in the list", at(items[0], "body"), nil)
	full := c.do(200, "GET", "/api/bins/dlr/items/"+ojson.String(at(items[0], "id")), nil)
	if !strings.Contains(ojson.String(at(full, "body")), "DELIVRD") {
		t.Error("the body is missing")
	}

	// matched by the id in the reply, even when the report comes first
	c.sms2(mock, 0)
	req.Set("callback", ojson.Of("correlateBy", "response", "from", "json", "path", "$.messageId"))
	req.Set("body", ojson.Of("mode", "json", "raw", `{"to":"+4915112345678","text":"x","callbackUrl":"`+ojson.String(at(c.do(200, "GET", "/api/bins", nil), "base"))+`/cb/dlr"}`))
	out = c.do(200, "POST", "/api/send", ojson.Of("request", req, "collectionId", at(col, "id"), "clientId", "tab2"))
	d = ev.wait(t, "callback-matched")
	c.eq("matched by the message id", at(d, "requestId"), at(out, "requestId"))
	c.eq("message id", at(d, "capture.correlationValue"), at(out, "requestId"))

	// the whole example suite passes
	suites := c.do(200, "GET", "/api/suites", nil).([]any)
	run := c.do(200, "POST", "/api/tests/run", ojson.Of("suiteId", at(suites[0], "id")))
	var res any
	c.until("the suite ends", func() bool {
		res = c.do(200, "GET", "/api/tests/"+ojson.String(at(run, "id")), nil)
		return at(res, "status") != "running"
	})
	if at(res, "status") != "passed" {
		t.Error("the example suite fails: " + ojson.Pretty(res))
	}
}

func (c *tc) sms2(mock obj, delay int) {
	mock.V("routes").([]any)[0].(obj).V("callback").(obj).Set("delayMs", delay)
	c.do(200, "PUT", "/api/mocks/"+ojson.String(mock.V("id")), ojson.Of("routes", mock.V("routes")))
}

func TestBinsListenersMocks(t *testing.T) {
	dir := t.TempDir()
	c := start(t, Config{DataDir: dir})
	c.do(400, "POST", "/api/bins", ojson.Of("id", "a b"))
	c.do(200, "POST", "/api/bins", ojson.Of("id", "pay", "maxItems", 3))
	c.do(409, "POST", "/api/bins", ojson.Of("id", "pay"))
	c.do(200, "PUT", "/api/bins/pay", ojson.Of("response", ojson.Of("status", 418, "headers", []any{}, "body", "tea", "delayMs", 0)))
	for i := range 5 {
		c.eq("reply", at(c.do(200, "POST", "/api/test-callback", ojson.Of("bin", "pay", "path", fmt.Sprint("/n", i), "body", `{"password":"hunter22"}`)), "status"), 418)
	}
	items := c.do(200, "GET", "/api/bins/pay/items", nil).([]any)
	c.eq("only the newest are kept", len(items), 3)
	c.eq("newest first", at(items[0], "path"), "/cb/pay/n4")

	port := freePort(t)
	l := c.do(200, "POST", "/api/listeners", ojson.Of("name", "Partner", "port", port, "defaultBin", "partner"))
	c.eq("listening", at(l, "running"), true)
	res, err := http.Post(fmt.Sprintf("http://127.0.0.1:%d/any/path", port), "text/plain", strings.NewReader("x"))
	if err != nil {
		t.Fatal(err)
	}
	res.Body.Close()
	items = c.do(200, "GET", "/api/bins/partner/items", nil).([]any)
	c.eq("recorded in the bin of the port", at(items[0], "listener"), "Partner")
	// a callback address for this bin points at the listener
	out := c.do(200, "POST", "/api/preview", ojson.Of("request", ojson.Of("url", "http://x.test/?u={{$callbackUrl(partner)}}")))
	if s := ojson.Compact(out); !strings.Contains(s, fmt.Sprint(port)) {
		t.Error("the listener is not used: " + s)
	}
	second := c.do(200, "POST", "/api/listeners", ojson.Of("name", "Same", "port", port))
	c.eq("a used port", at(second, "running"), false)
	if !strings.Contains(ojson.String(at(second, "error")), "in use") {
		t.Error(ojson.Compact(second))
	}
	c.do(200, "DELETE", "/api/listeners/"+ojson.String(at(second, "id")), nil)

	spec := `openapi: 3.0.0
info: {title: Shop}
servers: [{url: "https://shop.test/v2"}]
paths:
  /items: {get: {responses: {"200": {content: {application/json: {example: [1, 2]}}}}}}`
	m := c.do(200, "POST", "/api/mocks/from-openapi", ojson.Of("text", spec, "port", freePort(t)))
	c.eq("collection", at(m, "collection.name"), "Shop (mock)")
	col := c.do(200, "GET", "/api/workspace", nil)
	for _, x := range at(col, "collections").([]any) {
		if at(x, "name") == "Shop (mock)" {
			out := c.do(200, "POST", "/api/send", ojson.Of("request", at(x, "requests[0]"), "collectionId", at(x, "id")))
			c.eq("the collection reaches the mock", at(out, "response.status"), 200)
		}
	}
	id := ojson.String(at(m, "mock.id"))
	c.eq("logged", len(c.do(200, "GET", "/api/bins/mock-"+id+"/items", nil).([]any)), 1)
	c.until("the traffic shows the mock", func() bool {
		for _, f := range at(c.do(200, "GET", "/api/traffic", nil), "flows").([]any) {
			if at(f, "name") == "Shop" && fmt.Sprint(at(f, "total")) == "1" {
				return true
			}
		}
		return false
	})
	c.eq("stopped", at(c.do(200, "POST", "/api/mocks/"+id+"/stop", nil), "running"), false)

	// everything is back after a restart
	c.do(200, "POST", "/api/mocks/"+id+"/start", nil)
	c.s.Close()
	c.s.stop = nil
	c = start(t, Config{DataDir: dir})
	c.eq("mock", at(c.do(200, "GET", "/api/mocks", nil), "[0].running"), true)
	c.eq("listener", at(c.do(200, "GET", "/api/listeners", nil), "[0].running"), true)
	c.eq("callbacks", len(c.do(200, "GET", "/api/bins/pay/items", nil).([]any)), 3)
	c.do(200, "DELETE", "/api/mocks/"+id, nil)
	c.eq("the log of a deleted mock", len(c.do(200, "GET", "/api/bins/mock-"+id+"/items", nil).([]any)), 0)
}

func TestLoadRuns(t *testing.T) {
	c := start(t, Config{})
	ev := c.listen()
	mock, col := c.sms(20)
	reqs := []any{at(col, "requests[0].id")}
	target := ojson.Of("type", "collection", "collectionId", at(col, "id"), "requestIds", reqs)
	quick := ojson.Of("name", "Quick", "mode", "vus", "vus", 4, "iterations", 40, "durationSec", 0, "trackCallbacks", true, "callbackTimeoutMs", 5000, "thresholds", []any{ojson.Of("metric", "errorRate", "op", "<", "value", 1), ojson.Of("metric", "p95", "op", "<", "value", 0.0001)})
	c.do(200, "POST", "/api/runs", ojson.Of("target", target, "config", quick))
	ev.wait(t, "run-started")
	done := ev.wait(t, "run-finished")
	c.eq("requests", at(done, "summary.count"), 40)
	c.eq("callbacks", at(done, "callbacks.received"), 40)
	c.eq("delivered", at(done, "callbacks.statuses.DELIVRD"), 40)
	ev.wait(t, "runs-changed")
	id := ojson.String(at(done, "id"))
	list := c.do(200, "GET", "/api/runs", nil)
	c.eq("saved", at(list, "runs[0].id"), id)
	c.eq("failed threshold", at(list, "runs[0].passed"), false)
	c.eq("load is not recorded as callbacks", len(c.do(200, "GET", "/api/bins/dlr/items", nil).([]any)), 0)

	for format, part := range map[string]string{"html": "<svg", "csv": "second,started", "json": `"thresholds"`, "junit": "p95 &lt;"} {
		if _, text := c.raw("GET", "/api/runs/"+id+"/export?format="+format, ""); !strings.Contains(text, part) {
			t.Errorf("%s report: %.300s", format, text)
		} else if format == "junit" && xml.Unmarshal([]byte(text), new(struct{})) != nil {
			t.Error("the JUnit report is not XML")
		}
	}
	_, text := c.raw("GET", "/metrics", "")
	for _, part := range []string{`apistorm_requests_total{source="load",name="Load tests",status="202"} 40`, `apistorm_load_callbacks{test="Quick",target="",result="received"} 40`, `apistorm_requests_total{source="mock:`} {
		if !strings.Contains(text, part) {
			t.Error(part + " is missing in\n" + text)
		}
	}

	// two hosts at once, one of them production
	mk := func(name string, production bool) string {
		return ojson.String(at(c.do(200, "POST", "/api/targets", ojson.Of("name", name, "url", mock.V("baseUrl"), "production", production, "variables", []any{ojson.Of("key", "sender", "value", name)})), "id"))
	}
	a, b := mk("QA", false), mk("Live", true)
	long := ojson.Of("mode", "rate", "tps", 20, "durationSec", 60, "maxInFlight", 5)
	body := ojson.Of("target", target, "config", long, "targetIds", []any{a, b})
	ask := c.do(409, "POST", "/api/runs", body)
	c.eq("asks for production only", at(ask, "confirm[0].name"), "Live")
	body.Set("confirmed", []any{b})
	out := c.do(200, "POST", "/api/runs", body)
	c.eq("one run per host", len(at(out, "runs").([]any)), 2)
	first := "/api/runs/" + ojson.String(at(out, "id"))
	c.until("requests are sent", func() bool { return fmt.Sprint(at(c.do(200, "GET", first, nil), "live.iterations.completed")) != "0" })
	c.do(409, "DELETE", first, nil)
	c.do(200, "POST", first+"/reset", nil)
	c.do(200, "POST", "/api/runs/stop-all", nil)
	c.until("both stop", func() bool { return len(at(c.do(200, "GET", "/api/runs", nil), "active").([]any)) == 0 })
	c.eq("stopped", at(c.do(200, "GET", first, nil), "status"), "stopped")
	c.do(404, "POST", first+"/reset", nil)
	c.do(200, "POST", "/api/runs/"+id+"/keep", ojson.Of("keep", true))
	c.do(200, "DELETE", "/api/runs", nil)
	c.eq("a kept result stays", len(at(c.do(200, "GET", "/api/runs", nil), "runs").([]any)), 1)

	// only allowed hosts get load
	c.do(400, "PUT", "/api/settings", ojson.Of("loadHosts", []any{"http://x"}))
	c.do(200, "PUT", "/api/settings", ojson.Of("loadHosts", []any{"*.test.example.com"}))
	c.do(200, "POST", "/api/runs", ojson.Of("target", target, "config", with(quick, "iterations", 2, "trackCallbacks", false)))
	done = ev.wait(t, "run-finished")
	for at(done, "name") != "Quick" {
		done = ev.wait(t, "run-finished")
	}
	c.eq("nothing was sent", at(done, "summary.netErrors"), 2)
	if s := ojson.Compact(at(done, "summary.errors")); !strings.Contains(s, "not allowed") {
		t.Error(s)
	}
	p := c.do(200, "GET", "/api/presets", nil)
	c.eq("example load test", at(p, "[0].config.trackCallbacks"), true)
	if s := ojson.String(at(c.do(200, "POST", "/api/export/k6", ojson.Of("target", target, "config", long)), "script")); !strings.Contains(s, "constant-arrival-rate") {
		t.Errorf("k6: %.200s", s)
	}
}

func TestSchedules(t *testing.T) {
	dir := t.TempDir()
	c := start(t, Config{DataDir: dir})
	var hits atomic.Int64
	var note atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/hook" {
			b := make([]byte, 5000)
			n, _ := r.Body.Read(b)
			note.Store(string(b[:n]))
			return
		}
		if hits.Add(1); r.URL.Path == "/bad" {
			w.WriteHeader(500)
		}
	}))
	defer srv.Close()
	col := c.do(200, "POST", "/api/collections", ojson.Of("name", "S", "requests", []any{ojson.Of("name", "good", "url", srv.URL+"/good"), ojson.Of("name", "bad", "url", srv.URL+"/bad")}))
	id := at(col, "id")
	mk := func(kind string, x obj) string {
		return ojson.String(at(c.do(200, "POST", "/api/schedules", with(x, "name", kind, "kind", kind, "trigger", ojson.Of("type", "manual"))), "id"))
	}
	run := func(sid string) (last any) {
		c.do(200, "POST", "/api/schedules/"+sid+"/run", nil)
		c.until("the schedule ends", func() bool {
			for _, x := range c.do(200, "GET", "/api/schedules", nil).([]any) {
				if at(x, "id") == sid && at(x, "history[0]") != nil {
					last = at(x, "history[0]")
					return true
				}
			}
			return false
		})
		return last
	}
	good := mk("request", ojson.Of("request", ojson.Of("collectionId", id, "requestId", at(col, "requests[0].id"))))
	c.eq("request", at(run(good), "status"), "passed")
	bad := mk("request", ojson.Of("request", ojson.Of("collectionId", id, "requestId", at(col, "requests[1].id")), "notify", ojson.Of("webhookUrl", srv.URL+"/hook", "onlyOnFailure", true)))
	c.eq("status 500", at(run(bad), "status"), "failed")
	c.until("the notification arrives", func() bool { s, _ := note.Load().(string); return strings.Contains(s, "❌") })
	o := run(mk("bulk", ojson.Of("bulk", ojson.Of("collectionId", id, "iterations", 5, "concurrency", 2))))
	c.eq("bulk", at(o, "status"), "failed")
	c.do(200, "GET", "/api/runs/"+ojson.String(at(o, "runId")), nil)
	st := c.do(200, "POST", "/api/suites", ojson.Of("name", "T", "collectionId", id, "requests", []any{at(col, "requests[0].id")}))
	o = run(mk("suite", ojson.Of("suite", ojson.Of("suiteId", at(st, "id")))))
	c.eq("suite", at(o, "status"), "passed")
	hist := c.do(200, "GET", "/api/history", nil)
	if s := ojson.Compact(hist); !strings.Contains(s, "schedule: request") {
		t.Error("the history does not show where a request came from")
	}

	c.do(400, "POST", "/api/schedules", ojson.Of("kind", "request", "request", ojson.Of("requestId", "x"), "trigger", ojson.Of("type", "cron", "cron", "61 * * * *")))
	c.do(400, "POST", "/api/schedules", ojson.Of("kind", "request", "request", ojson.Of("requestId", "x"), "trigger", ojson.Of("type", "interval", "every", 0.01)))
	// production needs a confirmation when the schedule is saved, not when it runs
	prod := c.do(200, "POST", "/api/targets", ojson.Of("name", "Live", "url", srv.URL, "production", true))
	c.do(200, "PUT", "/api/suites/"+ojson.String(at(st, "id")), with(st, "targetIds", []any{at(prod, "id")}, "rev", nil))
	x := ojson.Of("name", "nightly", "kind", "suite", "suite", ojson.Of("suiteId", at(st, "id")), "trigger", ojson.Of("type", "cron", "cron", "0 3 * * *"))
	c.do(409, "POST", "/api/schedules", x)
	x.Set("confirmed", []any{at(prod, "id")})
	night := c.do(200, "POST", "/api/schedules", x)
	c.eq("in words", at(night, "triggerText"), "at 03:00")
	c.eq("confirmed", at(run(ojson.String(at(night, "id"))), "status"), "passed")

	n := hits.Load()
	c.do(200, "POST", "/api/schedules", ojson.Of("name", "soon", "kind", "request", "request", ojson.Of("collectionId", id, "requestId", at(col, "requests[0].id")), "trigger", ojson.Of("type", "once", "at", time.Now().Add(300*time.Millisecond).Format(time.RFC3339Nano))))
	c.until("the one-time schedule runs", func() bool { return hits.Load() == n+1 })
	c.do(200, "POST", "/api/schedules", ojson.Of("name", "missed", "kind", "request", "request", ojson.Of("collectionId", id, "requestId", at(col, "requests[0].id")), "trigger", ojson.Of("type", "once", "at", time.Now().Add(time.Hour).Format(time.RFC3339))))
	c.s.Close()
	// pretend that the server was off at that time
	st2, err := store.Open(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	docs, _ := st2.List("schedule", "")
	for _, d := range docs {
		if strings.Contains(string(d.Body), `"missed"`) {
			v, _ := ojson.Parse(d.Body)
			v.(obj).V("trigger").(obj).Set("at", time.Now().Add(-time.Hour).Format(time.RFC3339))
			if _, err := st2.Put(store.Put{Kind: "schedule", ID: d.ID, Body: []byte(ojson.Compact(v))}); err != nil {
				t.Fatal(err)
			}
		}
	}
	st2.Close()
	c.s.stop = nil
	c = start(t, Config{DataDir: dir})
	found := false
	for _, x := range c.do(200, "GET", "/api/schedules", nil).([]any) {
		if at(x, "name") == "missed" {
			found = true
			c.eq("missed", at(x, "state.lastStatus"), "missed")
			c.eq("switched off", at(x, "enabled"), false)
		}
	}
	c.eq("found", found, true)
}

func TestViewersSeeNoSecretsInCallbacks(t *testing.T) {
	c := start(t, Config{User: "boss", Password: "correct horse"}).with("Authorization", basic("boss", "correct horse"))
	c.do(200, "POST", "/api/users", ojson.Of("name", "eve", "password", "battery staple", "role", "viewer"))
	v := c.with("Authorization", basic("eve", "battery staple"))
	c.do(200, "POST", "/api/test-callback", ojson.Of("bin", "default", "path", "/x?token=abcdef123", "body", `{"apiKey":"k-123456","to":"491"}`))
	item := ojson.String(at(c.do(200, "GET", "/api/bins/default/items", nil), "[0].id"))
	see := func(u *tc) string { return ojson.Compact(u.do(200, "GET", "/api/bins/default/items/"+item, nil)) }
	if s := see(c); !strings.Contains(s, "k-123456") {
		t.Error("the editor must see everything: " + s)
	}
	s := see(v)
	_, e := v.raw("GET", "/api/bins/default/export", "")
	if s += e; strings.Contains(s, "k-123456") || strings.Contains(s, "abcdef123") || !strings.Contains(s, "491") {
		t.Error("the viewer sees: " + s)
	}
	v.do(403, "DELETE", "/api/bins/default/items", nil)
	v.do(403, "POST", "/api/runs", ojson.Of())
	v.do(403, "POST", "/api/mocks/sms", ojson.Of())
	if r, _ := v.raw("GET", "/metrics", ""); r.StatusCode != 200 {
		t.Error("a viewer may read the metrics")
	}
	if r, _ := v.with("Authorization", "").raw("GET", "/metrics", ""); r.StatusCode != 401 {
		t.Error("metrics without a login:", r.StatusCode)
	}
}

func TestNoLoadOnPublicDemoServices(t *testing.T) {
	for _, x := range []struct {
		hosts []string
		host  string
		ok    bool
	}{{nil, "httpbin.org", false}, {nil, "HTTPBIN.org:443", false}, {nil, "eu.httpbin.org", false}, {nil, "myhttpbin.org", true}, {nil, "localhost:9000", true},
		{[]string{"httpbin.org"}, "httpbin.org:443", true}, {[]string{"*.test"}, "qa.test", true}, {[]string{"*.test"}, "localhost", false}} {
		if err := allowed(x.hosts)(x.host); (err == nil) != x.ok {
			t.Errorf("%v %s: %v", x.hosts, x.host, err)
		}
	}
	// the address of a mock is not changed by an environment
	for _, r := range smsCollection("http://localhost:1").Requests {
		if !strings.HasPrefix(r.URL, "{{smsApi}}/") {
			t.Error(r.URL)
		}
	}
}
