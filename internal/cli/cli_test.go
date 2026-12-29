package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"apistorm/internal/ojson"
	"apistorm/internal/server"
)

type result struct {
	code     int
	out, err string
}

func apistorm(t *testing.T, stop chan os.Signal, args ...string) result {
	t.Helper()
	var o, e bytes.Buffer
	none := func(string) (string, error) { return filepath.Join(t.TempDir(), "none"), nil }
	c := Run(args[0], args[1:], server.Config{}, none, stop, &o, &e)
	return result{c, o.String(), e.String()}
}

func (r result) want(t *testing.T, code int, parts ...string) {
	t.Helper()
	if r.code != code {
		t.Fatalf("exit code %d, want %d\n%s\n%s", r.code, code, r.out, r.err)
	}
	for _, p := range parts {
		if !strings.Contains(r.out+r.err, p) {
			t.Errorf("%q is missing in\n%s\n%s", p, r.out, r.err)
		}
	}
}

// sms answers like an SMS API of a version; it returns what arrived as headers and body.
func sms(t *testing.T, version string) string {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/missing" {
			w.WriteHeader(404)
		}
		fmt.Fprintf(w, `{"id":"%d","to":%q,"version":%q,"key":%q}`, time.Now().UnixNano(), fmt.Sprint(b["to"]), version, r.Header.Get("X-Key"))
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func write(t *testing.T, name, text string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

const collection = `{"format":"apistorm-collection","version":1,"collection":{"name":"SMS","variables":[{"key":"base","value":"http://127.0.0.1:1"},{"key":"to","value":"100"}],"requests":[
 {"name":"Send","method":"POST","url":"{{base}}/send","headers":[{"key":"X-Key","value":"{{key}}"}],"body":{"mode":"json","raw":"{\"to\":\"{{to}}\"}"},"assertions":[{"type":"status","op":"eq","value":"200"},{"type":"jsonPath","path":"$.to","op":"eq","value":"{{to}}"}]},
 {"name":"Wrong","url":"{{base}}/missing","assertions":[{"type":"status","op":"eq","value":"200"}]}]}}`

func TestSend(t *testing.T) {
	t.Setenv("TMPDIR", t.TempDir())
	u := sms(t, "1")
	apistorm(t, nil, "send", u+"/a", "-H", "X-Key: k{{n}}", "--var", "n=7", "-d", `{"to":5}`, "-i").want(t, 0, `"to": "5"`, `"key": "k7"`, "200 OK", "Content-Type: application/json")
	apistorm(t, nil, "send", "curl -X POST "+u+`/a -H 'X-Key: c' -d '{"to":1}'`).want(t, 0, `"key": "c"`)
	apistorm(t, nil, "send", u+"/missing").want(t, 1, "404")
	apistorm(t, nil, "send", "http://127.0.0.1:1/").want(t, 1, "✖")
	f := write(t, "c.json", collection)
	apistorm(t, nil, "send", f, "--request", "send", "--var", "base="+u).want(t, 0, "✔ ", `"to": "100"`)
	apistorm(t, nil, "send", f, "--request", "Wrong", "--var", "base="+u).want(t, 1, "✖ ")
	out := filepath.Join(t.TempDir(), "x")
	apistorm(t, nil, "send", u, "-o", out, "-q").want(t, 0)
	if b, err := os.ReadFile(out); err != nil || !strings.Contains(string(b), `"version":"1"`) {
		t.Error(string(b), err)
	}
	for _, x := range [][]string{{"send"}, {"send", "nothing.json"}, {"send", f}, {"send", u, "--nope"}, {"send", u, "--var"}, {"send", u, "--var", "x"}, {"send", f, "--request", "x"}, {"send", u, "extra"}, {"run", u, "--threshold", "x<1"}, {"run", u, "--duration", "soon"}, {"compare", u}, {"test", "--suite", "x", u}} {
		apistorm(t, nil, x...).want(t, 2, "apistorm: ")
	}
	if l, _ := os.ReadDir(os.Getenv("TMPDIR")); len(l) > 0 {
		t.Error("left behind:", l)
	}
}

func TestTestAndCompare(t *testing.T) {
	a, b, same := sms(t, "1"), sms(t, "2"), sms(t, "1")
	f, rows := write(t, "c.json", collection), write(t, "rows.csv", "\ufeffto;x\n1;a\n2;b\n")
	env := write(t, "env.json", `{"format":"apistorm-environment","environment":{"name":"QA","variables":[{"key":"base","value":"`+a+`"},{"key":"key","value":"secret-1","secret":true}]}}`)
	dir := t.TempDir()
	apistorm(t, nil, "test", f, "--env", env, "--request", "Send", "--data-file", rows, "--junit", dir+"/j.xml", "--report", dir+"/r.html", "--json", dir+"/r.json").want(t, 0, "Send [row 1]", "Send [row 2]", "2 passed, 0 failed", "PASSED")
	for _, n := range []string{"j.xml", "r.html", "r.json"} {
		if x, err := os.ReadFile(filepath.Join(dir, n)); err != nil || !bytes.Contains(x, []byte("Send")) {
			t.Error(n, err)
		}
	}
	apistorm(t, nil, "test", f, "--env", env).want(t, 1, "✖ Wrong", "1 passed, 1 failed", "FAILED")
	hosts := []string{"--host", "qa=" + a, "--host", "live=" + b}
	apistorm(t, nil, append([]string{"compare", f, "--request", "Send", "--ignore", "$.id"}, hosts...)...).want(t, 1, `live: $.version: expected "1", got "2"`)
	apistorm(t, nil, append([]string{"compare", f, "--request", "Send", "--ignore", "$.id", "--baseline", "live"}, hosts...)...).want(t, 1, `qa: $.version: expected "2", got "1"`)
	apistorm(t, nil, "compare", a+"/x", "--host", "qa="+a, "--host", same).want(t, 0, "PASSED") // the id is found to change by itself
}

func TestRun(t *testing.T) {
	a, b := sms(t, "1"), sms(t, "2")
	dir := t.TempDir()
	apistorm(t, nil, "run", a, "--vus", "2", "--iterations", "20", "--threshold", "p95<5000", "--fail-on-error", "--report", dir+"/r.html", "--csv", dir+"/r.csv", "--junit", dir+"/r.xml").want(t, 0, "requests ... 20", "✔ p95", "✔ PASSED")
	apistorm(t, nil, "run", a+"/missing", "--vus", "1", "--iterations", "3", "--fail-on-error", "-q").want(t, 1, `"passed":false`, `"count":3`)
	apistorm(t, nil, "run", write(t, "c.json", collection), "--request", "Send", "--vus", "1", "--iterations", "5", "--host", "qa="+a, "--host", "new="+b, "--json", dir+"/h.json").want(t, 0, "SMS on qa", "SMS on new")
	for _, n := range []string{"r.html", "r.csv", "r.xml", "h-qa.json", "h-new.json"} {
		if x, err := os.ReadFile(filepath.Join(dir, n)); err != nil || len(x) < 50 {
			t.Error(n, err)
		}
	}
	apistorm(t, nil, "run", "https://httpbin.org/get", "--vus", "1", "--iterations", "1").want(t, 0, "public demo service") // refused before anything is sent
	stop := make(chan os.Signal, 1)
	time.AfterFunc(700*time.Millisecond, func() { stop <- os.Interrupt })
	apistorm(t, stop, "run", a, "--tps", "20", "--duration", "1m").want(t, 1, "STOPPED")
}

func TestWorkspaceAndSharedServer(t *testing.T) {
	a := sms(t, "1")
	dir := t.TempDir()
	s, err := server.Start(server.Config{DataDir: dir, User: "admin", Password: "long-password-1"})
	if err != nil {
		t.Fatal(err)
	}
	base := "http://" + s.Addr()
	do := func(path, body string) any {
		t.Helper()
		r, _ := http.NewRequest("POST", base+path, strings.NewReader(body))
		r.SetBasicAuth("admin", "long-password-1")
		res, err := http.DefaultClient.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var v ojson.Object
		if err := json.NewDecoder(res.Body).Decode(&v); err != nil || res.StatusCode != 200 {
			t.Fatal(res.StatusCode, err, ojson.Compact(&v))
		}
		return &v
	}
	id := func(v any) string { x, _ := ojson.Lookup(v, "$.id"); return ojson.String(x) }
	var file struct{ Collection json.RawMessage }
	_ = json.Unmarshal([]byte(collection), &file)
	col := id(do("/api/collections", string(file.Collection)))
	live := id(do("/api/targets", `{"name":"Live","url":"`+a+`","production":true}`))
	do("/api/suites", `{"name":"Smoke","collectionId":"`+col+`","targetIds":["`+live+`"]}`)
	do("/api/presets", `{"name":"Small","config":{"mode":"vus","vus":1,"durationSec":0,"iterations":2},"target":{"type":"request","request":{"url":"`+a+`"}}}`)
	tok, _ := ojson.Lookup(do("/api/me/tokens", `{"name":"ci"}`), "$.token")

	shared := []string{"--server", base, "--token", ojson.String(tok)}
	with := func(l []string, args ...string) []string { return append(args, l...) }
	apistorm(t, nil, "test", "--suite", "Smoke", "--server", base).want(t, 2, "--token")
	apistorm(t, nil, with(shared, "test", "--suite", "smoke")...).want(t, 2, "Live is marked as production", "--yes")
	apistorm(t, nil, with(shared, "test", "--suite", "smoke", "--yes")...).want(t, 1, "✔ Send", "✖ Wrong")
	apistorm(t, nil, with(shared, "test", "--collection", "SMS", "--request", "Send", "--target", "Live", "--yes")...).want(t, 0, "PASSED")
	apistorm(t, nil, with(shared, "test", "--collection", "SMS", "--host", "x="+a+"/v2")...).want(t, 2, "production") // the same host, given by address
	apistorm(t, nil, with(shared, "run", "--preset", "Small", "--threshold", "errorRate<1")...).want(t, 0, "requests ... 2")
	apistorm(t, nil, with(shared, "run", "--preset", "Large")...).want(t, 2, "There are: Small")
	apistorm(t, nil, "test", "--suite", "Smoke", "--data-dir", dir).want(t, 2, "--server")
	s.Close()
	apistorm(t, nil, "test", "--suite", "Smoke", "--data-dir", dir, "--yes").want(t, 1, "✔ Send", "✖ Wrong") // no login is needed for the own files
	apistorm(t, nil, "test", "--collection", "SMS", "--data-dir", t.TempDir()).want(t, 2, "there are none")
}

func TestConvert(t *testing.T) {
	f := write(t, "c.json", collection)
	for to, part := range map[string]string{"openapi": `"openapi": "3`, "openapi-yaml": "openapi: ", "postman": "v2.1.0", "apistorm": "apistorm-collection", "apistorm-yaml": "format: apistorm-collection", "curl": "curl ", "k6": "k6/http"} {
		apistorm(t, nil, "convert", f, "--to", to).want(t, 0, part, "/send")
	}
	apistorm(t, nil, "convert", f, "--to", "word").want(t, 2)
}
