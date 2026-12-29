package server

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"apistorm/internal/ojson"
	"apistorm/internal/store"
)

type obj = *ojson.Object

type tc struct {
	t   *testing.T
	s   *Server
	hdr map[string]string
}

func start(t *testing.T, cfg Config) *tc {
	t.Helper()
	if cfg.DataDir == "" {
		cfg.DataDir = t.TempDir()
	}
	cfg.Web = fstest.MapFS{"index.html": {Data: []byte("<!doctype html>page")}}
	s, err := Start(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if s.stop != nil {
			s.Close()
		}
	})
	return &tc{t, s, map[string]string{}}
}

func (c *tc) with(k, v string) *tc {
	h := map[string]string{k: v}
	for a, b := range c.hdr {
		if a != k {
			h[a] = b
		}
	}
	return &tc{c.t, c.s, h}
}

func (c *tc) raw(method, path, body string) (*http.Response, string) {
	c.t.Helper()
	req, _ := http.NewRequest(method, "http://"+c.s.Addr()+path, strings.NewReader(body))
	for k, v := range c.hdr {
		if k == "Host" {
			req.Host = v
		} else {
			req.Header.Set(k, v)
		}
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		c.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	return res, string(b)
}

// do calls the API, expects a status and returns the parsed reply.
func (c *tc) do(want int, method, path string, body any) any {
	c.t.Helper()
	b := ""
	switch x := body.(type) {
	case nil:
	case string:
		b = x
	default:
		b = ojson.Compact(x)
	}
	res, text := c.raw(method, path, b)
	if res.StatusCode != want {
		c.t.Fatalf("%s %s: status %d, want %d: %.300s", method, path, res.StatusCode, want, text)
	}
	v, err := ojson.Parse([]byte(text))
	if err != nil {
		c.t.Fatalf("%s %s: %v in %.200s", method, path, err, text)
	}
	return v
}

func at(v any, path string) any { x, _ := ojson.Lookup(v, path); return x }

func (c *tc) eq(what string, got, want any) {
	c.t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		c.t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func with(v any, kv ...any) obj {
	o := ojson.From(v).(obj)
	n := ojson.New()
	for _, k := range o.Keys {
		n.Set(k, o.V(k))
	}
	for i := 0; i < len(kv); i += 2 {
		n.Set(kv[i].(string), kv[i+1])
	}
	return n
}

func target1(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"path":%q,"q":%q,"auth":%q,"body":%q,"id":"id-%s"}`, r.URL.Path, r.URL.RawQuery, r.Header.Get("Authorization"), b, r.URL.Query().Get("n"))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestWorkspaceConflictsAndRestore(t *testing.T) {
	c := start(t, Config{})
	col := c.do(200, "POST", "/api/collections", `{"name":"SMS","variables":[{"key":"a","value":"1"}],"requests":[{"name":"one","url":"u1"},{"name":"two","url":"u2"}]}`)
	id := at(col, "id").(string)
	path := "/api/collections/" + id
	one := at(col, "requests[0]")
	rp := path + "/requests/" + at(one, "id").(string)

	saved := c.do(200, "PUT", rp, with(one, "name", "one b"))
	if num(at(saved, "rev")) <= num(at(one, "rev")) {
		t.Error("the revision must grow")
	}
	conflict := c.do(409, "PUT", rp, with(one, "name", "lost update"))
	c.eq("conflict shows the present state", at(conflict, "current.name"), "one b")
	c.eq("and who saved it", at(conflict, "by"), "local")
	c.do(200, "PUT", rp, with(one, "name", "forced", "rev", 0))

	// a new request can be placed after another one
	c.do(200, "PUT", path+"/requests/new-1?after="+at(one, "id").(string), `{"name":"between"}`)
	names := func() (s string) {
		for _, r := range at(c.do(200, "GET", "/api/workspace", nil), "collections").([]any) {
			if at(r, "id") == id {
				for _, q := range at(r, "requests").([]any) {
					s += at(q, "name").(string) + ","
				}
			}
		}
		return s
	}
	c.eq("order", names(), "forced,between,two,")

	// changing the collection leaves the requests alone, whatever the client sends
	up := c.do(200, "PUT", path, `{"name":"SMS 2","variables":[],"requests":[]}`)
	c.eq("collection", fmt.Sprint(at(up, "name"), at(up, "variables"), at(up, "requests.length")), "SMS 2[]3")

	c.do(200, "DELETE", path+"/requests/new-1", nil)
	c.do(200, "DELETE", path, nil)
	c.eq("deleted", names(), "")
	c.do(404, "PUT", rp, one)
	revs := c.do(200, "GET", "/api/revisions?kind=collection&id="+id, nil)
	c.eq("last action", at(revs, "[0].action"), "deleted")
	back := c.do(200, "POST", "/api/revisions/"+ojson.String(at(revs, "[0].n"))+"/restore", nil)
	c.eq("restored documents", at(back, "restored"), 3)
	c.eq("restored without the request deleted before", names(), "forced,two,")
	// an old state of a request
	revs = c.do(200, "GET", "/api/revisions?kind=request&id="+at(one, "id").(string), nil)
	last := at(revs, fmt.Sprintf("[%d].n", len(revs.([]any))-1))
	c.eq("old content", at(c.do(200, "GET", "/api/revisions/"+ojson.String(last), nil), "content.name"), "one")
	c.do(200, "POST", "/api/revisions/"+ojson.String(last)+"/restore", nil)
	c.eq("old state is back", names(), "one,two,")
	// a request cannot be taken over by another collection
	other := at(c.do(200, "POST", "/api/collections", `{"name":"X"}`), "id").(string)
	c.do(400, "PUT", "/api/collections/"+other+"/requests/"+at(one, "id").(string), one)
	c.do(404, "GET", "/api/nothing", nil)
	c.do(400, "PUT", rp, `{"name":`)
}

func TestSendKeepsVariablesOfParallelRequests(t *testing.T) {
	c, srv := start(t, Config{}), target1(t)
	env := c.do(200, "POST", "/api/environments", ojson.Of("name", "QA", "variables", []any{ojson.Of("key", "host", "value", srv.URL), ojson.Of("key", "pw", "value", "p1", "secret", true)}))
	eid := at(env, "id").(string)
	col := c.do(200, "POST", "/api/collections", `{"name":"C","auth":{"type":"bearer","token":"{{pw}}"},"scripts":{"pre":"","post":"pm.collectionVariables.set('last', 'x')"}}`)
	send := func(n int) any {
		return c.do(200, "POST", "/api/send", ojson.Of("environmentId", eid, "collectionId", at(col, "id"), "request", ojson.Of("method", "POST", "url", fmt.Sprintf("{{host}}/sms?n=%d", n),
			"body", ojson.Of("mode", "json", "raw", `{"to":"{{$randomInt(5,5)}}"}`), "extract", []any{ojson.Of("var", fmt.Sprintf("v%d", n), "from", "json", "path", "$.id")},
			"assertions", []any{ojson.Of("type", "status", "value", 200)}, "scripts", ojson.Of("pre", "", "post", fmt.Sprintf("pm.environment.set('s%d','1')", n)))))
	}
	var wg sync.WaitGroup
	for n := range 20 {
		wg.Go(func() {
			out := send(n)
			if at(out, "response.status") != json.Number("200") || at(out, "assertions[0].pass") != true {
				t.Errorf("%s", ojson.Compact(out))
			}
			reply, _ := ojson.Parse([]byte(at(out, "response.body").(string)))
			if at(reply, "auth") != "Bearer p1" || at(reply, "body") != `{"to":"5"}` {
				t.Errorf("sent: %s", ojson.Compact(reply))
			}
		})
	}
	wg.Wait()
	ws := c.do(200, "GET", "/api/workspace", nil)
	vars := map[string]string{}
	for _, e := range at(ws, "environments").([]any) {
		if at(e, "id") == eid {
			for _, v := range at(e, "variables").([]any) {
				vars[at(v, "key").(string)] = at(v, "value").(string)
			}
		}
	}
	for n := range 20 {
		if vars[fmt.Sprintf("v%d", n)] != fmt.Sprintf("id-%d", n) || vars[fmt.Sprintf("s%d", n)] != "1" {
			t.Fatalf("a variable was lost: %v", vars)
		}
	}
	hist := c.do(200, "GET", "/api/history", nil).([]any)
	c.eq("history", len(hist), 20)
	item := c.do(200, "GET", "/api/history/"+at(hist[0], "id").(string), nil)
	c.eq("the response of an old request", at(item, "result.response.status"), 200)
	c.eq("cleared", at(c.do(200, "DELETE", "/api/history", nil), "deleted"), 20)

	bad := c.do(200, "POST", "/api/send", `{"request":{"url":"http://127.0.0.1:1/"}}`)
	c.eq("refused connection", at(bad, "response.errorCode"), "ECONNREFUSED")
	c.do(400, "POST", "/api/send", `{}`)
}

func TestCancelSend(t *testing.T) {
	c := start(t, Config{})
	hit := make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hit <- true
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srv.Close()
	done := make(chan any)
	go func() {
		done <- c.do(200, "POST", "/api/send", ojson.Of("clientId", "x", "request", ojson.Of("url", srv.URL)))
	}()
	<-hit
	began := time.Now()
	c.do(200, "POST", "/api/send/cancel", `{"clientId":"x"}`)
	out := <-done
	if time.Since(began) > 2*time.Second || at(out, "response.error") == nil {
		t.Errorf("cancel: %v", ojson.Compact(out))
	}
}

func TestLoginRolesAndMasking(t *testing.T) {
	c := start(t, Config{User: "boss", Password: "correct horse"})
	c.do(401, "GET", "/api/workspace", nil)
	c.do(401, "GET", "/api/events", nil)
	c.eq("session", at(c.do(200, "GET", "/api/session", nil), "login"), true)
	c.do(401, "POST", "/api/login", `{"name":"boss","password":"wrong"}`)
	res, _ := c.raw("POST", "/api/login", `{"name":"Boss","password":"correct horse"}`)
	ck := res.Cookies()[0]
	if !ck.HttpOnly || ck.SameSite != http.SameSiteLaxMode {
		t.Errorf("cookie %+v", ck)
	}
	admin := c.with("Cookie", ck.Name+"="+ck.Value)
	admin.do(200, "POST", "/api/users", `{"name":"qa","role":"viewer","password":"viewer pass"}`)
	admin.do(400, "POST", "/api/users", `{"name":"QA","role":"viewer","password":"viewer pass"}`)
	admin.do(400, "POST", "/api/users", `{"name":"x","role":"viewer","password":"short"}`)
	dev := admin.do(200, "POST", "/api/users", `{"name":"dev","role":"editor","password":"editor pass"}`)
	admin.do(200, "POST", "/api/environments", `{"name":"P","variables":[{"key":"k","value":"topsecret","secret":true},{"key":"u","value":"plain"}]}`)
	col := admin.do(200, "POST", "/api/collections", `{"name":"S","auth":{"type":"basic","username":"u","password":"topsecret"},"requests":[{"name":"r","auth":{"type":"bearer","token":"topsecret"}},{"name":"v","auth":{"type":"bearer","token":"{{k}}"}}]}`)

	qa := c.with("Authorization", "Basic cWE6dmlld2VyIHBhc3M=")
	for _, p := range []string{"/api/workspace", "/api/export/collection/" + at(col, "id").(string), "/api/export/collection/" + at(col, "id").(string) + "?format=curl&resolve=1"} {
		if r, text := qa.raw("GET", p, ""); r.StatusCode != 200 || strings.Contains(text, "topsecret") {
			t.Errorf("%s shows a secret to a viewer or fails: %d", p, r.StatusCode)
		}
	}
	for _, r := range qa.do(200, "GET", "/api/revisions", nil).([]any) {
		if text := ojson.Compact(qa.do(200, "GET", "/api/revisions/"+ojson.String(at(r, "n")), nil)); strings.Contains(text, "topsecret") {
			t.Errorf("a revision shows a secret: %s", text)
		}
	}
	if _, text := qa.raw("GET", "/api/workspace", ""); !strings.Contains(text, "plain") || !strings.Contains(text, "{{k}}") {
		t.Error("only secrets are masked")
	}
	for _, x := range [][2]string{{"POST", "/api/send"}, {"POST", "/api/collections"}, {"PUT", "/api/globals"}, {"GET", "/api/users"}, {"GET", "/api/export/workspace"}, {"POST", "/api/storage/cleanup"}, {"POST", "/api/preview"}, {"POST", "/api/codegen"}} {
		qa.do(403, x[0], x[1], `{}`)
	}
	// everybody chooses the active environment for themselves
	qa.do(200, "PUT", "/api/settings", `{"activeEnvironmentId":"mine"}`)
	qa.do(403, "PUT", "/api/settings", `{"historyLimit":5}`)
	if v := at(admin.do(200, "GET", "/api/workspace", nil), "settings.activeEnvironmentId"); v == "mine" {
		t.Error("the active environment leaked to another user")
	}

	// tokens for scripts and pipelines
	ed := c.with("Authorization", "Basic ZGV2OmVkaXRvciBwYXNz")
	ed.do(403, "GET", "/api/users", nil)
	tok := at(ed.do(200, "POST", "/api/me/tokens", `{"name":"ci","days":1}`), "token").(string)
	ci := c.with("Authorization", "Bearer "+tok)
	ci.do(200, "GET", "/api/workspace", nil)
	c.with("Authorization", "Bearer wrong").do(401, "GET", "/api/workspace", nil)

	// a disabled user is out at once, also with a remembered login
	admin.do(200, "PUT", "/api/users/"+at(dev, "id").(string), `{"role":"editor","disabled":true}`)
	ed.do(401, "GET", "/api/workspace", nil)
	ci.do(401, "GET", "/api/workspace", nil)
	me := at(admin.do(200, "GET", "/api/session", nil), "user.id").(string)
	admin.do(400, "PUT", "/api/users/"+me, `{"role":"viewer"}`)

	// guessing gets slower, even for the right password
	for range 5 {
		c.do(401, "POST", "/api/login", `{"name":"boss","password":"wrong"}`)
	}
	c.do(429, "POST", "/api/login", `{"name":"boss","password":"correct horse"}`)
	admin.do(200, "GET", "/api/workspace", nil)
	admin.do(200, "POST", "/api/logout", nil)
	admin.do(401, "GET", "/api/workspace", nil)
}

func TestOtherSitesCannotUseTheServer(t *testing.T) {
	c := start(t, Config{})
	if r, _ := c.with("Host", "evil.example").raw("GET", "/api/workspace", ""); r.StatusCode != 403 {
		t.Errorf("DNS rebinding: %d", r.StatusCode)
	}
	c.with("Origin", "https://evil.example").do(403, "POST", "/api/collections", `{}`)
	c.with("Sec-Fetch-Site", "cross-site").do(403, "POST", "/api/send", `{}`)
	c.with("Origin", "http://"+c.s.Addr()).do(200, "POST", "/api/collections", `{}`)
	if r, text := c.raw("GET", "/", ""); r.StatusCode != 200 || !strings.Contains(text, "page") || r.Header.Get("Content-Security-Policy") == "" {
		t.Error("page")
	}
}

func TestFirstUserAndNetworkAccess(t *testing.T) {
	c := start(t, Config{})
	c.do(200, "POST", "/api/send", `{"request":{"url":"http://127.0.0.1:1/"}}`)
	c.do(400, "POST", "/api/users", `{"name":"a","role":"viewer","password":"12345678"}`)
	res, _ := c.raw("POST", "/api/users", `{"name":"a","role":"admin","password":"12345678"}`)
	c.do(401, "GET", "/api/workspace", nil)
	in := c.with("Cookie", res.Cookies()[0].Name+"="+res.Cookies()[0].Value)
	c.eq("own history is kept", len(in.do(200, "GET", "/api/history", nil).([]any)), 1)
	if at(in.do(200, "GET", "/api/workspace", nil), "settings.activeEnvironmentId") == "" {
		t.Error("the active environment is kept")
	}

	var logs bytes.Buffer
	n := start(t, Config{Host: "0.0.0.0", Log: func(m string) { logs.WriteString(m) }})
	n.do(401, "GET", "/api/workspace", nil)
	_, rest, _ := strings.Cut(logs.String(), "with the password ")
	pass, _, _ := strings.Cut(rest, " ")
	n.do(200, "POST", "/api/login", ojson.Of("name", "admin", "password", pass))
}

func TestImportExport(t *testing.T) {
	c := start(t, Config{})
	in := c.do(200, "POST", "/api/import", ojson.Of("text", `openapi: 3.0.0
info: {title: Msg, version: "1"}
servers: [{url: "https://a.io"}]
paths: {/sms: {post: {summary: Send, requestBody: {content: {application/json: {schema: {type: object, properties: {to: {type: string}}}}}}, responses: {"202": {description: ok}}}}}`))
	id := at(in, "summary.collectionId").(string)
	for _, f := range []string{"native", "yaml", "postman", "openapi", "openapi-yaml"} {
		r, text := c.raw("GET", "/api/export/collection/"+id+"?format="+f, "")
		if r.StatusCode != 200 || strings.Contains(text, `"rev"`) {
			t.Fatalf("%s: %d", f, r.StatusCode)
		}
		again := c.do(200, "POST", "/api/import", ojson.Of("text", text, "filename", "x"))
		c.eq(f, fmt.Sprint(at(again, "kind"), at(again, "summary.requests")), "collection1")
	}
	for _, f := range []string{"curl", "k6"} {
		if _, text := c.raw("GET", "/api/export/collection/"+id+"?format="+f, ""); !strings.Contains(text, "/sms") {
			t.Errorf("%s: %s", f, text)
		}
	}
	c.eq("cURL", at(c.do(200, "POST", "/api/import", `{"text":"curl https://a.io/x"}`), "request.url"), "https://a.io/x")
	c.do(200, "PUT", "/api/globals", `[{"key":"g","value":"1","enabled":true}]`)
	_, backup := c.raw("GET", "/api/export/workspace", "")
	d := start(t, Config{})
	out := d.do(200, "POST", "/api/import", ojson.Of("text", backup, "mode", "replace"))
	c.eq("backup", at(out, "summary.collections.length"), 7)
	ws := d.do(200, "GET", "/api/workspace", nil)
	c.eq("replaced", fmt.Sprint(at(ws, "collections.length"), at(ws, "environments.length"), at(ws, "globals[0].key")), "71g")
	d.do(200, "POST", "/api/codegen", `{"lang":"python","request":{"url":"https://a.io"}}`)
}

func TestMigrationFromNodeVersion(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"collections":  `[{"id":"c1","name":"Old","variables":[],"auth":{"type":"none"},"requests":[{"id":"r1","name":"A","url":"u","headers":[{"key":"n","value":5}]},{"id":"r1","name":"same id"}]}]`,
		"environments": `[{"id":"e1","name":"QA","variables":[{"key":"k","value":"v"}]}]`, "globals": `[{"key":"g","value":true}]`,
		"settings": `{"historyLimit":50,"activeEnvironmentId":"e1","publicCallbackBase":""}`,
		"history":  `[{"id":"h2","at":"2026-02-02T00:00:00.000Z","request":{"url":"b"}},{"id":"h1","at":"2026-01-01T00:00:00.000Z","request":{"url":"a"}}]`,
		"presets":  `[{"id":"p1","name":"P"}]`, "runs-index": `[{"id":"run1","startedAt":"2026-01-01T00:00:00.000Z"},{"id":"gone"}]`, "schedules": `[{"id":"s1","name":"S","enabled":true}]`,
	}
	_ = os.Mkdir(filepath.Join(dir, "runs"), 0o700)
	files["runs/run1"] = `{"id":"run1","timeline":[]}`
	for k, v := range files {
		if err := os.WriteFile(filepath.Join(dir, k+".json"), []byte(v), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var log string
	c := start(t, Config{DataDir: dir, Log: func(m string) { log = m }})
	ws := c.do(200, "GET", "/api/workspace", nil)
	c.eq("workspace", fmt.Sprint(at(ws, "collections.length"), at(ws, "collections[0].requests.length"), at(ws, "collections[0].id"), at(ws, "settings.activeEnvironmentId"), at(ws, "settings.historyLimit"), at(ws, "globals[0].value"), at(ws, "presets[0].id")), fmt.Sprint(json.Number("1"), json.Number("2"), "c1", "e1", json.Number("50"), "true", "p1"))
	c.eq("history order", at(c.do(200, "GET", "/api/history", nil), "[0].id"), "h2")
	if e, err := c.s.st.Entry("run", "run1"); err != nil || len(e.Detail) == 0 {
		t.Error("run result", err)
	}
	if !strings.Contains(log, "2 requests") || !strings.Contains(log, "1 load test results could not") {
		t.Error(log)
	}
	for k, v := range files {
		if b, _ := os.ReadFile(filepath.Join(dir, k+".json")); string(b) != v {
			t.Errorf("%s was changed", k)
		}
	}
	// the second start does not import again, and a second server cannot use the same folder
	if _, err := Start(Config{DataDir: dir, Web: fstest.MapFS{}}); err == nil {
		t.Error("two servers use the same data")
	}
	c.do(200, "DELETE", "/api/collections/c1", nil)
	c.s.Close()
	c.s.stop = nil
	c2 := start(t, Config{DataDir: dir})
	c.eq("not imported twice", at(c2.do(200, "GET", "/api/workspace", nil), "collections.length"), 0)
}

func TestEventsAndCleanup(t *testing.T) {
	c := start(t, Config{})
	res, err := http.Get("http://" + c.s.Addr() + "/api/events")
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	lines := make(chan string, 100)
	go func() {
		sc := bufio.NewScanner(res.Body)
		for sc.Scan() {
			lines <- sc.Text()
		}
		close(lines)
	}()
	c.do(200, "POST", "/api/collections", `{"name":"E"}`)
	wait := func(want string) {
		t.Helper()
		for {
			select {
			case l, more := <-lines:
				if strings.Contains(l, want) {
					return
				}
				if !more {
					t.Fatal("the stream ended")
				}
			case <-time.After(3 * time.Second):
				t.Fatalf("no event %s", want)
			}
		}
	}
	wait("workspace-changed")

	old := time.Now().AddDate(0, 0, -40).UnixMilli()
	for i := range 6 {
		e := store.Entry{Kind: "history", ID: fmt.Sprint("x", i), Owner: "local", Body: []byte(`{}`)}
		if i < 4 {
			e.At = old
		}
		if e.Keep = i == 0; c.s.st.AddEntry(e) != nil {
			t.Fatal("entry")
		}
	}
	c.eq("dry run", at(c.do(200, "POST", "/api/storage/cleanup", `{"kinds":["history","revisions"],"days":30,"dryRun":true}`), "deleted.history"), 3)
	c.eq("nothing deleted yet", len(c.do(200, "GET", "/api/history", nil).([]any)), 6)
	if err := c.s.expire(time.Now()); err != nil {
		t.Fatal(err)
	}
	c.eq("automatic cleanup keeps new and marked items", len(c.do(200, "GET", "/api/history", nil).([]any)), 3)
	c.do(200, "POST", "/api/storage/cleanup", `{"kinds":["history"],"days":0}`)
	c.eq("all but the marked one", len(c.do(200, "GET", "/api/history", nil).([]any)), 1)
	c.do(400, "POST", "/api/storage/cleanup", `{"kinds":["collection"],"days":0}`)
	c.do(400, "POST", "/api/storage/cleanup", `{"kinds":["history"]}`)
	if at(c.do(200, "GET", "/api/storage", nil), "bytes") == json.Number("0") {
		t.Error("size")
	}
}

func num(v any) float64 { f, _ := v.(json.Number).Float64(); return f }
