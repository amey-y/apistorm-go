package server

import (
	"archive/zip"
	"bytes"
	"encoding/csv"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"apistorm/internal/ojson"
)

func (c *tc) fetch(path string) []byte {
	c.t.Helper()
	res, err := http.Get("http://" + c.s.Addr() + path)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != 200 {
		c.t.Fatal(path, res.StatusCode, err, string(b))
	}
	return b
}

func (c *tc) demo(api bool) (conn, centre string, out any) {
	c.t.Helper()
	out = c.do(200, "POST", "/api/smpp/demo", ojson.Of("port", freePort(c.t), "apiPort", freePort(c.t), "api", api))
	conn, centre = "/api/smpp/connections/"+ojson.String(at(out, "connection.id")), "/api/smpp/centres/"+ojson.String(at(out, "centre.id"))
	c.do(200, "PUT", centre, ojson.Of("answerMs", 0, "answerJitterMs", 0, "reportMs", 30, "reportJitterMs", 0))
	c.until("the connection is bound", func() bool { return strings.Contains(ojson.Compact(at(c.conn(conn), "links")), `"bound"`) })
	return conn, centre, out
}

func (c *tc) conn(path string) any {
	id := path[strings.LastIndex(path, "/")+1:]
	for _, x := range at(c.do(200, "GET", "/api/smpp", nil), "connections").([]any) {
		if at(x, "id") == id {
			return x
		}
	}
	return nil
}

func TestSMPPConnection(t *testing.T) {
	c := start(t, Config{})
	conn, centre, _ := c.demo(false)
	v := c.conn(conn)
	c.eq("the password stays here", at(v, "password"), masked)
	c.do(200, "POST", conn+"/trace", ojson.Of("on", true))

	send := func(code int, to, text string) any {
		return c.do(code, "POST", conn+"/send", ojson.Of("message", ojson.Of("from", "TEST", "to", to, "text", text)))
	}
	x := send(200, "+49 151 123", strings.Repeat("a", 200))
	c.eq("parts", len(at(x, "parts").([]any)), 2)
	send(200, "49151000000", "refused")
	send(400, "", "nobody")
	send(400, "{{unknown}}", "nobody")
	var act any
	c.until("the reports arrive", func() bool {
		act = c.do(200, "GET", conn+"/activity", nil)
		return strings.Count(ojson.Compact(at(act, "sent")), `"report":"DELIVRD"`) == 2
	})
	s := ojson.Compact(at(act, "sent"))
	if !strings.Contains(s, "0x00000045") && !strings.Contains(s, "SUBMITFAIL") && !strings.Contains(s, "SUBMIT_FAIL") {
		t.Error("the refusal is not shown: " + s)
	}
	trace := at(act, "trace").([]any)
	if len(trace) == 0 {
		t.Fatal("nothing traced")
	}
	p := c.do(200, "GET", conn+"/pdu/"+ojson.String(at(trace[0], "n")), nil)
	if len(at(p, "fields").([]any)) == 0 || at(p, "hex") == "" {
		t.Error(ojson.Pretty(p))
	}
	last := ojson.String(at(act, "last"))
	c.eq("only what is new", len(at(c.do(200, "GET", conn+"/activity?after="+last, nil), "sent").([]any)), 0)

	msgs := c.do(200, "GET", centre+"/messages", nil).([]any)
	c.eq("newest first", at(msgs[0], "text"), "refused")
	c.do(200, "POST", centre+"/incoming", ojson.Of("from", "49170", "to", "TEST", "text", "STOP"))
	c.until("the reply of a phone", func() bool {
		return strings.Contains(ojson.Compact(at(c.do(200, "GET", conn+"/activity", nil), "inbound")), `"STOP"`)
	})
	if b := string(c.fetch(conn + "/inbound.csv")); !strings.Contains(b, "STOP") {
		t.Error(b)
	}

	// the masked password is kept, new settings need a new connection
	v = c.do(200, "PUT", conn, ojson.Of("name", "Renamed", "password", masked, "rev", at(c.conn(conn), "rev")))
	c.eq("only the name changed", at(v, "stale"), false)
	c.do(409, "PUT", conn, ojson.Of("name", "Older", "rev", 1))
	c.eq("what the page got can be saved", at(c.do(200, "PUT", conn, c.conn(conn)), "stale"), false)
	m0 := c.do(200, "GET", "/api/smpp", nil)
	c.do(200, "PUT", centre, at(m0, "centres[0]"))
	v = c.do(200, "PUT", conn, ojson.Of("window", 3))
	c.eq("other settings", at(v, "stale"), true)
	c.do(200, "POST", conn+"/connect", nil)
	c.until("bound again", func() bool { return strings.Contains(ojson.Compact(at(c.conn(conn), "links")), `"bound"`) })
	c.do(200, "POST", conn+"/disconnect", nil)
	c.eq("closed", at(c.conn(conn), "open"), false)
	send(200, "49151", "connects by itself")

	// production asks first
	c.do(200, "PUT", conn, ojson.Of("production", true))
	ask := send(409, "49151", "x")
	id := at(ask, "confirm[0].id")
	c.do(200, "POST", conn+"/send", ojson.Of("message", ojson.Of("to", "49151", "text", "x"), "confirmed", []any{id}))

	c.do(200, "POST", centre+"/stop", nil)
	c.do(409, "POST", centre+"/incoming", ojson.Of("from", "1", "text", "x"))
	c.do(200, "DELETE", conn, nil)
	c.do(200, "DELETE", centre, nil)
	c.do(404, "GET", conn+"/activity", nil)
	m := c.do(200, "POST", "/api/smpp/measure", ojson.Of("text", "नमस्ते", "encoding", "", "long", ""))
	c.eq("parts", at(m, "parts"), 1)
}

func TestEndToEnd(t *testing.T) {
	c := start(t, Config{})
	conn, centre, out := c.demo(true)
	check := func() any {
		run := c.do(200, "POST", "/api/tests/run", ojson.Of("suiteId", at(out, "suiteId")))
		var res any
		c.until("the suite ends", func() bool {
			res = c.do(200, "GET", "/api/tests/"+ojson.String(at(run, "id")), nil)
			return at(res, "status") != "running"
		})
		return res
	}
	res := check()
	if at(res, "status") != "passed" {
		t.Fatal(ojson.Pretty(res))
	}
	if s := ojson.Compact(res); strings.Count(s, `"arrival"`) < 3 || !strings.Contains(s, `"DELIVRD"`) {
		t.Error("the way of the message is missing: " + s)
	}
	// the network refuses what the API accepted
	c.do(200, "PUT", centre, ojson.Of("outcomes", []any{ojson.Of("value", "UNDELIV", "weight", 1, "error", "001")}))
	suite := "/api/suites/" + ojson.String(at(out, "suiteId"))
	d := at(find1(c.do(200, "GET", "/api/suites", nil), at(out, "suiteId")), "delivery").(obj)
	d.Set("expect", "DELIVRD")
	c.do(200, "PUT", suite, ojson.Of("name", "x", "collectionId", at(out, "collection.id"), "delivery", d))
	res = check()
	c.eq("not delivered", at(res, "status"), "failed")
	// and without the way over SMPP nothing arrives
	c.do(200, "POST", conn+"/disconnect", nil)
	d.Set("timeoutMs", 500)
	c.do(200, "PUT", suite, ojson.Of("name", "x", "collectionId", at(out, "collection.id"), "delivery", d))
	if s := ojson.Compact(check()); !strings.Contains(s, "did not reach the message centre") {
		t.Error(s)
	}
}

func find1(l any, id any) any {
	for _, x := range l.([]any) {
		if at(x, "id") == id {
			return x
		}
	}
	return nil
}

func TestSMPPLoad(t *testing.T) {
	c := start(t, Config{})
	conn, _, out := c.demo(false)
	spec := ojson.Of("count", 1000, "layout", "message", "templates", []any{ojson.Of("text", "Hi {first_name}, code {otp}", "id", "1107")}, "seed", 7)
	r := c.do(200, "POST", "/api/runs", ojson.Of("name", "Campaign", "config", ojson.Of("name", "Campaign", "mode", "rate", "tps", 400, "durationSec", 0, "maxIterations", 300, "untilDone", true, "trackCallbacks", true, "callbackTimeoutMs", 5000, "data", ojson.Of("generator", spec)),
		"target", ojson.Of("type", "smpp", "connectionIds", []any{at(out, "connection.id")}, "keepMessages", true, "message", ojson.Of("from", "TEST", "to", "{{number}}", "text", "Hi {{number}}"))))
	id := ojson.String(at(r, "runs[0].id"))
	if id == "" {
		id = ojson.String(at(r, "id"))
	}
	c.do(200, "POST", "/api/runs/"+id+"/pause", nil)
	c.do(200, "POST", "/api/runs/"+id+"/resume", nil)
	c.do(400, "POST", "/api/runs/"+id+"/rate", ojson.Of("tps", 0))
	c.do(200, "POST", "/api/runs/"+id+"/rate", ojson.Of("tps", 1000))
	var res any
	c.until("the run ends", func() bool {
		res = c.do(200, "GET", "/api/runs/"+id, nil)
		return at(res, "status") != nil && at(res, "status") != "running"
	})
	s := ojson.Compact(res)
	if !strings.Contains(s, `"smpp"`) || !strings.Contains(s, `"DELIVRD":300`) {
		t.Error(s[:min(len(s), 3000)])
	}
	var file any
	c.until("the file is complete", func() bool {
		l := c.do(200, "GET", "/api/files", nil).([]any)
		if len(l) != 1 {
			return false
		}
		file = l[0]
		return at(file, "finished") != nil
	})
	b := c.fetch(fmt.Sprintf("/api/files/%v/download/%v", at(file, "id"), at(file, "files[0].name")))
	lines, err := csv.NewReader(bytes.NewReader(b)).ReadAll()
	if err != nil {
		t.Fatal(err)
	}
	c.eq("a line per message", len(lines), 301)
	seen := map[string]bool{}
	for _, l := range lines[1:] {
		seen[l[1]] = true
		if l[9] != "DELIVRD" {
			t.Fatal(l)
		}
	}
	if len(seen) < 250 {
		t.Error("the numbers repeat", len(seen))
	}
	// not counted twice
	n := 0.0
	for _, x := range at(c.do(200, "GET", "/api/traffic", nil), "flows").([]any) {
		if ojson.String(at(x, "source")) == "load" {
			n++
		}
	}
	c.eq("load source", n, 0.0)
	if m := string(c.fetch("/metrics")); !strings.Contains(m, "smpp_binds{") {
		t.Error("no binds in the metrics")
	}
	_ = conn
}

func TestGeneratorAndFiles(t *testing.T) {
	c := start(t, Config{})
	spec := ojson.Of("count", 500, "layout", "message", "templates", []any{ojson.Of("text", "Hi {first_name}, code {otp}", "id", "1107")}, "seed", 7, "formats", []any{"csv", "xlsx"})
	c.do(400, "POST", "/api/generator/preview", ojson.Of("count", -1))
	c.do(400, "POST", "/api/generator/preview", ojson.Of("count", 5, "colums", 1))
	c.do(200, "POST", "/api/generator/preview", spec)
	rows := c.do(200, "POST", "/api/generator/rows", ojson.Of("count", 20))
	c.eq("rows", len(at(rows, "rows").([]any)), 20)
	p := c.do(200, "POST", "/api/generator/presets", ojson.Of("name", "Small", "spec", spec))
	c.eq("saved", at(p, "name"), "Small")
	j := c.do(200, "POST", "/api/generator/generate", spec)
	path := "/api/files/" + ojson.String(at(j, "id"))
	var job any
	c.until("the files are written", func() bool {
		job = find1(c.do(200, "GET", "/api/files", nil), at(j, "id"))
		return at(job, "finished") != nil
	})
	c.eq("files", len(at(job, "files").([]any)), 3)
	b := c.fetch(path + "/zip")
	z, err := zip.NewReader(bytes.NewReader(b), int64(len(b)))
	if err != nil || len(z.File) != 3 {
		t.Fatal(err, z)
	}
	c.do(200, "GET", path+"/summary", nil)
	c.do(404, "GET", path+"/download/..%2f..%2fapistorm.db", nil)
	c.do(200, "POST", path+"/keep", ojson.Of("keep", true))
	time.Sleep(20 * time.Millisecond)
	clean := func(dry bool) string {
		return ojson.Compact(c.do(200, "POST", "/api/storage/cleanup", ojson.Of("kinds", []any{"file"}, "days", 0, "dryRun", dry)))
	}
	clean(false)
	c.eq("kept", len(at(find1(c.do(200, "GET", "/api/files", nil), at(j, "id")), "files").([]any)), 3)
	c.do(200, "POST", path+"/keep", ojson.Of("keep", false))
	if s := clean(true); !strings.Contains(s, "1") {
		t.Error(s)
	}
	clean(false)
	if x := find1(c.do(200, "GET", "/api/files", nil), at(j, "id")); x != nil && at(x, "expired") != true {
		t.Error(ojson.Compact(x))
	}
}

// Two versions of an application send to one message centre. Each must get its own message, even when they send the same.
func TestTwoVersionsOneCentre(t *testing.T) {
	c := start(t, Config{})
	conn, centre, out := c.demo(true)
	col := at(out, "collection.id")
	second := c.do(200, "POST", "/api/smpp/connections", ojson.Of("name", "B", "host", "127.0.0.1", "port", at(c.conn(conn), "port"), "systemId", "version-b", "password", "x"))
	idB := ojson.String(at(second, "id"))
	c.do(200, "POST", "/api/smpp/connections/"+idB+"/connect", nil)
	c.until("the second is bound", func() bool {
		return strings.Contains(ojson.Compact(at(c.conn("/api/smpp/connections/"+idB), "links")), `"bound"`)
	})
	routes := at(out, "mock.routes").([]any)
	routes[0].(obj).V("callback").(obj).Set("via", idB)
	mockB := c.do(200, "POST", "/api/mocks", ojson.Of("name", "B", "port", freePort(t), "routes", routes))
	var ids []any
	for _, x := range [][3]any{{"A", at(out, "mock.baseUrl"), "apistorm"}, {"B", at(mockB, "baseUrl"), "version-b"}} {
		ids = append(ids, at(c.do(200, "POST", "/api/targets", ojson.Of("name", x[0], "url", x[1], "systemId", x[2])), "id"))
	}
	reqs := []any{}
	for _, x := range at(c.do(200, "GET", "/api/workspace", nil), "collections").([]any) {
		if at(x, "id") == col {
			reqs = append(reqs, at(x, "requests[0].id"))
		}
	}
	test := func() any {
		run := c.do(200, "POST", "/api/tests/run", ojson.Of("name", "x", "collectionId", col, "requests", reqs, "targetIds", ids, "compare", "baseline", "baselineId", ids[0], "rules", ojson.Of("ignore", []any{"messageId", "acceptedAt"}),
			"delivery", ojson.Of("report", true, "compare", true, "timeoutMs", 3000, "centreId", at(out, "centre.id"), "number", "to", "text", "text", "sender", "from")))
		var res any
		c.until("the test ends", func() bool {
			res = c.do(200, "GET", "/api/tests/"+ojson.String(at(run, "id")), nil)
			return at(res, "status") != "running"
		})
		return res
	}
	res := test()
	if at(res, "status") != "passed" {
		t.Fatal(ojson.Pretty(res))
	}
	c.eq("message of A", at(res, "steps[0].cells[0].delivery.arrival.systemId"), "apistorm")
	c.eq("message of B", at(res, "steps[0].cells[1].delivery.arrival.systemId"), "version-b")
	// version B sends another text
	routes[0].(obj).V("callback").(obj).Set("text", "{{request.body.text}}!")
	c.do(200, "PUT", "/api/mocks/"+ojson.String(at(mockB, "id")), ojson.Of("routes", routes))
	res = test()
	c.eq("A", at(res, "steps[0].cells[0].verdict"), "pass")
	c.eq("B", at(res, "steps[0].cells[1].verdict"), "fail")
	_ = centre
}

func TestBackupOfSMPP(t *testing.T) {
	c := start(t, Config{})
	c.demo(true)
	c.do(200, "POST", "/api/sms-templates", ojson.Of("name", "Hello", "submit", ojson.Of("to", "49151", "text", "x")))
	backup := string(c.fetch("/api/export/workspace"))
	n := start(t, Config{})
	n.do(200, "POST", "/api/import", ojson.Of("text", backup, "mode", "merge"))
	all := n.do(200, "GET", "/api/smpp", nil)
	c.eq("connections", len(at(all, "connections").([]any)), 1)
	c.eq("does not connect by itself", at(all, "connections[0].open"), false)
	c.eq("nor open a port", at(all, "centres[0].running"), false)
	c.eq("messages", len(n.do(200, "GET", "/api/sms-templates", nil).([]any)), 1)
	suite := n.do(200, "GET", "/api/suites", nil).([]any)[0]
	c.eq("the test finds its centre", at(suite, "delivery.centreId"), at(all, "centres[0].id"))
	if s := ojson.Compact(n.do(200, "GET", "/api/mocks", nil)); !strings.Contains(s, ojson.String(at(all, "connections[0].id"))) {
		t.Error("the mock does not find its connection")
	}
}
