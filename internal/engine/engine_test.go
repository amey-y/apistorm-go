package engine

import (
	"compress/gzip"
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/tmpl"
)

func request(t *testing.T, js string) *model.Request {
	t.Helper()
	r := new(model.Request)
	if err := json.Unmarshal([]byte(js), r); err != nil {
		t.Fatal(err)
	}
	return r.Normalize()
}

func scopes() *Scopes { return NewScopes(nil, nil, nil) }

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s: got %v, want %v", what, got, want)
	}
}

func runTest(t *testing.T, code string, r *scriptRun) ScriptResult {
	t.Helper()
	r.ctx = context.Background()
	if r.request == nil {
		r.request = model.NewRequest()
	}
	if r.scopes == nil {
		r.scopes = scopes()
	}
	c := &tmpl.Ctx{Layers: r.scopes.layers()}
	r.expand = c.Expand
	return NewSandbox().run(code, r)
}

func TestScriptAPI(t *testing.T) {
	sc := scopes()
	sc.Env["user"] = "bob"
	sc.Globals["old"] = "x"
	ch := NewChanges()
	res := &Response{Status: 201, StatusText: "Created", Headers: []Header{{"Content-Type", "application/json"}, {"X-Id", "42"}},
		Body: []byte(`{"id":7,"items":[1,2,3],"user":{"name":"Ann"},"ok":true}`), Timings: Timings{Total: 12}}
	out := runTest(t, `
		const j = pm.response.json();
		pm.test('status', () => pm.response.to.have.status(201));
		pm.test('chain', () => { pm.expect(j).to.have.property('id').that.is.a('number'); pm.expect(j.items).to.have.length.above(2); pm.expect(j.items).to.include(2); });
		pm.test('nested', () => pm.expect(j).to.have.nested.property('user.name', 'Ann'));
		pm.test('eql', () => pm.expect(j.user).to.eql({ name: 'Ann' }));
		pm.test('negation', () => { pm.expect(j.id).to.not.equal(8); pm.response.to.not.have.status(500); });
		pm.test('fails', () => pm.expect(j.id).to.equal(8));
		pm.test('async', async () => { await sleep(5); pm.expect(1).to.be.below(2); });
		pm.test('ok', () => { pm.response.to.be.ok; pm.response.to.be.json; pm.response.to.have.header('x-id', '42'); });
		pm.test.skip('later');
		pm.environment.set('token', 'abc'); pm.environment.set('obj', { a: 1 }); pm.globals.unset('old'); pm.collectionVariables.set('c', 5);
		pm.variables.set('local', 'L');
		pm.test('replaceIn', () => pm.expect(pm.variables.replaceIn('{{user}}-{{token}}-{{local}}')).to.equal('bob-abc-L'));
		tests['legacy'] = responseCode.code === 201;
		tests['legacy bad'] = false;
		console.log('hello', { a: [1, 'x'] }, null, undefined);
		console.warn('careful');
		pm.test('crypto', () => {
			pm.expect(CryptoJS.HmacSHA256('data', 'key').toString()).to.equal('5031fe3d989c6d1537a013fa6e739da23463fdaec3b70137d828e36ace221bd0');
			pm.expect(CryptoJS.enc.Base64.stringify(CryptoJS.SHA256('a'))).to.equal('ypeBEsobvcr6wjGzmiPcTaeG7/gUfE5yuYB3ha/uSLs=');
			pm.expect(require('crypto').createHmac('sha256', 'key').update('da').update('ta').digest('hex')).to.equal(CryptoJS.HmacSHA256('data', 'key').toString());
			pm.expect(CryptoJS.enc.Base64.stringify(CryptoJS.enc.Utf8.parse('héllo ₹'))).to.equal('aMOpbGxvIOKCuQ==');
			pm.expect(utils.unbase64('aMOpbGxvIOKCuQ==')).to.equal('héllo ₹');
			pm.expect(atob(btoa('hi'))).to.equal('hi');
			pm.expect(utils.uuid()).to.match(/^[0-9a-f]{8}-/);
		});
	`, &scriptRun{phase: "post", response: res, scopes: sc, changes: ch})
	if out.Error != "" {
		t.Fatal(out.Error)
	}
	got := map[string]Check{}
	for _, c := range out.Tests {
		got[c.Name] = c
	}
	for _, name := range []string{"status", "chain", "nested", "eql", "negation", "async", "ok", "replaceIn", "legacy", "crypto"} {
		if c, ok := got[name]; !ok || !c.Pass {
			t.Errorf("test %q should pass: %+v", name, c)
		}
	}
	if got["fails"].Pass || got["fails"].Error != "expected 7 to equal 8" || got["legacy bad"].Pass || !got["later"].Skipped {
		t.Errorf("unexpected results: %+v", got)
	}
	eq(t, "env", sc.Env["token"]+sc.Env["obj"], `abc{"a":1}`)
	eq(t, "changes", fmt.Sprint(ch.Env, ch.Collection, ch.Globals), "map[obj:true token:true] map[c:true] map[old:false]")
	eq(t, "logs", len(out.Logs), 2)
	eq(t, "log text", out.Logs[0].Text, "hello { a: [ 1, \"x\" ] } null undefined")
	eq(t, "log level", out.Logs[1].Level, "warn")
}

func TestScriptLimits(t *testing.T) {
	quick := 150 * time.Millisecond
	for name, code := range map[string]string{"loop": "console.log('before'); while (true) {}", "never settles": "await new Promise(() => {})", "long sleep": "await sleep(5000)", "loop after await": "await sleep(1); for (;;) {}"} {
		start := time.Now()
		out := runTest(t, code, &scriptRun{phase: "pre", timeout: quick})
		if !strings.Contains(out.Error, "did not finish within 150 ms") {
			t.Errorf("%s: %q", name, out.Error)
		}
		if time.Since(start) > 2*time.Second {
			t.Errorf("%s took %v", name, time.Since(start))
		}
		if name == "loop" && len(out.Logs) != 1 {
			t.Errorf("logs before the timeout are lost")
		}
	}
	if out := runTest(t, "const = 5", &scriptRun{phase: "pre"}); !strings.Contains(out.Error, "SyntaxError") {
		t.Errorf("syntax error: %q", out.Error)
	}
	if out := runTest(t, "null.x", &scriptRun{phase: "pre"}); !strings.Contains(out.Error, "TypeError") {
		t.Errorf("type error: %q", out.Error)
	}
	if out := runTest(t, "pm.execution.skipRequest()", &scriptRun{phase: "pre"}); !out.SkipRequest {
		t.Error("skipRequest")
	}
	if out := runTest(t, "function f() { f() } f()", &scriptRun{phase: "pre"}); out.Error == "" {
		t.Error("endless recursion must fail")
	}
	// nothing of the host is reachable
	if out := runTest(t, "for (const n of ['process','Deno','fetch','XMLHttpRequest','native']) if (typeof globalThis[n] !== 'undefined') throw new Error(n); require('fs')", &scriptRun{phase: "pre"}); !strings.Contains(out.Error, `Module "fs" is not available`) {
		t.Errorf("sandbox: %q", out.Error)
	}
}

func TestSandboxReuseKeepsScriptsApart(t *testing.T) {
	sb := NewSandbox()
	base := func(phase string) *scriptRun {
		return &scriptRun{ctx: context.Background(), phase: phase, request: model.NewRequest(), scopes: scopes(), expand: func(s string) string { return s }, timeout: 100 * time.Millisecond}
	}
	if r := sb.run("while(true){}", base("pre")); r.Error == "" {
		t.Fatal("expected a timeout")
	}
	r := sb.run("pm.test('a', () => {}); setTimeout(() => console.log('late'), 1)", base("pre"))
	if r.Error != "" || len(r.Tests) != 1 {
		t.Fatalf("the sandbox does not recover from a timeout: %+v", r)
	}
	if r := sb.run("pm.test('b', () => {})", base("pre")); len(r.Tests) != 1 || r.Tests[0].Name != "b" {
		t.Fatalf("results leak between scripts: %+v", r)
	}
}

func TestPipeline(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/token" {
			fmt.Fprint(w, `{"token":"T1"}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(202)
		out, _ := json.Marshal(map[string]any{"messageId": 9007199254740993, "sig": r.Header.Get("X-Sig"), "auth": r.Header.Get("Authorization"), "body": string(b), "q": r.URL.RawQuery})
		w.Write(out)
	}))
	defer srv.Close()
	r := request(t, `{"method":"POST","url":"{{base}}/send","params":[{"key":"a b","value":"{{who}}&1"}],"body":{"mode":"json","raw":"{\"to\":\"{{who}}\"}"},
		"assertions":[{"type":"status","op":"eq","value":"2xx"},{"type":"jsonPath","path":"$.messageId","op":"eq","value":"9007199254740993"},{"type":"jsonPath","path":"$.nope","op":"exists"}],
		"extract":[{"var":"mid","from":"json","path":"$.messageId"}],
		"scripts":{"pre":"const r = await pm.sendRequest(pm.variables.get('base') + '/token'); pm.environment.set('tok', r.json().token); pm.request.headers.upsert({key:'Authorization', value:'Bearer {{tok}}'}); pm.request.headers.add({key:'X-Sig', value: utils.hmac('sha256','k', pm.request.body.raw)});",
			"post":"pm.test('extracted is visible', () => pm.expect(pm.variables.get('mid')).to.equal('9007199254740993')); pm.execution.setNextRequest('B')"}}`)
	sc := scopes()
	sc.Env["base"], sc.Env["who"] = srv.URL, "+91"
	before, _ := json.Marshal(r)
	out := Execute(r, Options{Scopes: sc, Changes: NewChanges(), KeepBody: true})
	if out.Err != "" || out.Response.Err != "" {
		t.Fatal(out.Err, out.Response)
	}
	v, _ := ojson.Parse(out.Response.Body)
	eq(t, "query", ojson.String(v.(*ojson.Object).V("q")), "a+b=%2B91%261")
	eq(t, "auth", ojson.String(v.(*ojson.Object).V("auth")), "Bearer T1")
	eq(t, "body", ojson.String(v.(*ojson.Object).V("body")), `{"to":"+91"}`)
	eq(t, "signature", len(ojson.String(v.(*ojson.Object).V("sig"))), 64)
	eq(t, "extracted", out.Extracted["mid"], "9007199254740993")
	pass := ""
	for _, c := range out.Checks {
		pass += fmt.Sprint(c.Pass, " ")
	}
	eq(t, "checks", pass, "true true false true ")
	if out.NextRequest == nil || *out.NextRequest != "B" {
		t.Error("setNextRequest")
	}
	if after, _ := json.Marshal(r); string(after) != string(before) {
		t.Error("a script changed the stored request")
	}
}

func TestClient(t *testing.T) {
	var hits atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s|%s|%s", r.Method, r.Header.Get("Authorization"), r.Header.Get("X-Keep"))
	}))
	defer other.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/gzip":
			w.Header().Set("Content-Encoding", "gzip")
			z := gzip.NewWriter(w)
			z.Write([]byte(strings.Repeat("a", 5000)))
			z.Close()
		case "/away":
			http.Redirect(w, r, other.URL, 302)
		case "/loop":
			http.Redirect(w, r, "/loop", 302)
		case "/slow":
			select {
			case <-time.After(3 * time.Second):
			case <-r.Context().Done():
			}
		case "/big":
			w.Write(make([]byte, 3000))
		case "/agent":
			fmt.Fprint(w, r.UserAgent(), "|", r.Host)
		}
	}))
	defer srv.Close()
	get := func(path string, o SendOpts, h ...Header) *Response {
		o.Follow = true
		return Send(&Prepared{Method: "POST", URL: srv.URL + path, Headers: h, Body: []byte("x")}, o)
	}
	r := get("/gzip", SendOpts{})
	if len(r.Body) != 5000 || r.BytesIn >= 5000 || r.BytesIn == 0 {
		t.Errorf("gzip: %d bytes, %d received", len(r.Body), r.BytesIn)
	}
	r = get("/away", SendOpts{}, Header{"Authorization", "secret"}, Header{"X-Keep", "1"})
	eq(t, "redirect to another host drops credentials", string(r.Body), "GET||1")
	eq(t, "redirects", len(r.Redirects), 1)
	eq(t, "loop ends", len(get("/loop", SendOpts{}).Redirects), 10)
	r = get("/slow", SendOpts{Timeout: 50 * time.Millisecond})
	eq(t, "timeout", r.Err, "ETIMEDOUT: Timeout after 50 ms")
	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(30*time.Millisecond, cancel)
	eq(t, "cancel", get("/slow", SendOpts{Ctx: ctx}).ErrCode, "ECANCELLED")
	r = get("/big", SendOpts{MaxBody: 1000})
	eq(t, "limit", fmt.Sprint(len(r.Body), r.Truncated, r.BytesIn), "1000 true 3000")
	eq(t, "own agent and host", string(get("/agent", SendOpts{}, Header{"user-agent", "mine"}, Header{"HOST", "sms.test"}).Body), "mine|sms.test")
	eq(t, "refused", Send(&Prepared{Method: "GET", URL: "http://127.0.0.1:1/"}, SendOpts{}).ErrCode, "ECONNREFUSED")
	if !get("/agent", SendOpts{}).Reused {
		t.Error("connections are not reused")
	}
}

func TestPrepareURL(t *testing.T) {
	for in, want := range map[string]string{
		"example.com":                      "http://example.com/",
		" https://x.test/a b?q=ü&p=%zz#fr": "https://x.test/a%20b?q=%C3%BC&p=%25zz",
		"http://x.test/a%2Fb?x=1+2":        "http://x.test/a%2Fb?x=1+2",
		"http://[::1]:80/x":                "http://[::1]:80/x",
		"http://x.test?a={{nope}}":         "http://x.test/?a=%7B%7Bnope%7D%7D",
	} {
		p, err := Prepare(request(t, `{"auth":{"type":"none"},"url":`+ojson.Compact(in)+`}`), &tmpl.Ctx{}, nil, nil)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		eq(t, in, p.URL, want)
	}
	for in, want := range map[string]string{"": "Invalid URL", "http://{{host}}/x": "Unresolved variable in host: {{host}}", "ftp://x": "Unsupported protocol ftp:", "http://": "Invalid URL"} {
		_, err := Prepare(request(t, `{"url":`+ojson.Compact(in)+`}`), &tmpl.Ctx{}, nil, nil)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: got %v, want %s", in, err, want)
		}
	}
}

func TestOAuthSharesOneToken(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		id, secret, _ := r.BasicAuth()
		r.ParseForm()
		if id != "me" || secret != "s3" || r.Form.Get("grant_type") != "client_credentials" {
			w.WriteHeader(401)
			fmt.Fprint(w, `{"error":"invalid_client"}`)
			return
		}
		time.Sleep(30 * time.Millisecond)
		fmt.Fprintf(w, `{"access_token":"tok%d","token_type":"bearer","expires_in":3600}`, n)
	}))
	defer srv.Close()
	ts := NewTokens(nil)
	cfg := model.Auth{"type": "oauth2", "tokenUrl": srv.URL, "clientId": "{{id}}", "clientSecret": "s3"}
	expand := func(s string) string { return strings.ReplaceAll(s, "{{id}}", "me") }
	var wg sync.WaitGroup
	for range 50 {
		wg.Go(func() {
			if tok, err := ts.Get(cfg, expand, false, false); err != nil || tok.AccessToken != "tok1" {
				t.Errorf("%v %v", tok, err)
			}
		})
	}
	wg.Wait()
	eq(t, "token requests", calls.Load(), 1)
	ts.change(func() {
		for k, v := range ts.m {
			old := *v
			old.ExpiresAt = time.Now().UnixMilli() - 1
			ts.m[k] = &old
		}
	})
	tok, _ := ts.Get(cfg, expand, false, false)
	eq(t, "after expiry", tok.AccessToken, "tok2")
	cfg["clientSecret"] = "wrong"
	if _, err := ts.Get(cfg, expand, false, false); err == nil || !strings.Contains(err.Error(), "invalid_client") {
		t.Errorf("a wrong secret must not reuse the old token: %v", err)
	}
}

func TestJWT(t *testing.T) {
	rk, _ := rsa.GenerateKey(rand.Reader, 2048)
	ek, _ := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	toPEM := func(k any) string {
		b, _ := x509.MarshalPKCS8PrivateKey(k)
		return string(pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: b}))
	}
	pay := ojson.Of("sub", "x")
	split := func(tok string) ([]byte, []byte) {
		i := strings.LastIndex(tok, ".")
		s, _ := base64.RawURLEncoding.DecodeString(tok[i+1:])
		h := sha256.Sum256([]byte(tok[:i]))
		return h[:], s
	}
	tok, err := SignJWT("RS256", "", false, toPEM(rk), nil, pay)
	if err != nil {
		t.Fatal(err)
	}
	h, s := split(tok)
	if rsa.VerifyPKCS1v15(&rk.PublicKey, crypto.SHA256, h, s) != nil {
		t.Error("RS256 does not verify")
	}
	tok, err = SignJWT("ES256", "", false, toPEM(ek), nil, pay)
	if err != nil {
		t.Fatal(err)
	}
	h, s = split(tok)
	if len(s) != 64 || !ecdsa.Verify(&ek.PublicKey, h, new(big.Int).SetBytes(s[:32]), new(big.Int).SetBytes(s[32:])) {
		t.Error("ES256 does not verify")
	}
	// the example of jwt.io
	tok, _ = SignJWT("HS256", "your-256-bit-secret", false, "", nil, ojson.Of("sub", "1234567890", "name", "John Doe", "iat", json.Number("1516239022")))
	eq(t, "HS256", tok, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiIxMjM0NTY3ODkwIiwibmFtZSI6IkpvaG4gRG9lIiwiaWF0IjoxNTE2MjM5MDIyfQ.SflKxwRJSMeKKF2QT4fwpMeJf36POk6yJV_adQssw5c")
}

// The GET example of the AWS Signature v4 documentation.
func TestAWSVector(t *testing.T) {
	p := &Prepared{Method: "GET", URL: "https://iam.amazonaws.com/?Action=ListUsers&Version=2010-05-08", Headers: []Header{{"Content-Type", "application/x-www-form-urlencoded; charset=utf-8"}}}
	a := model.Auth{"accessKey": "AKIDEXAMPLE", "secretKey": "wJalrXUtnFEMI/K7MDENG+bPxRfiCYEXAMPLEKEY", "service": "iam"}
	if err := p.signAWS(a, func(s string) string { return s }, time.Date(2015, 8, 30, 12, 36, 0, 0, time.UTC)); err != nil {
		t.Fatal(err)
	}
	eq(t, "signature", p.Signing.Signature, "5d672d79c15b13162d9279b0855cfba6789a8edb4c82c400e06b5924a6f2b5d7")
}

func TestHMAC(t *testing.T) {
	p := &Prepared{Method: "POST", URL: "https://x.test/a?b=1", Body: []byte("{}")}
	a := model.Auth{"secret": "k", "stringToSign": `{method}\n{path}\n{body}`, "headerName": "X-Sign", "headerValue": "v1={signature}", "outputEncoding": "base64"}
	if err := p.signHMAC(a, func(s string) string { return s }); err != nil {
		t.Fatal(err)
	}
	eq(t, "string to sign", p.Signing.StringToSign, "POST\n/a\n{}")
	eq(t, "header", p.Header("x-sign"), "v1="+encodeBytes(mac(sha256.New, []byte("k"), []byte("POST\n/a\n{}")), "base64"))
	if p.Header("X-Timestamp") == "" {
		t.Error("the default timestamp header is missing")
	}
}

func TestChecks(t *testing.T) {
	res := &Response{Status: 404, Headers: []Header{{"X-A", "1"}}, Timings: Timings{Total: 120}, Body: []byte(`{"a":{"b":[{"c":"x1"},{"c":null}]},"n":1.50,"big":123456789012345678901234567890}`)}
	for _, c := range []struct {
		js   string
		want bool
	}{
		{`{"type":"status","value":"4xx"}`, true}, {`{"type":"status","value":"200,404"}`, true}, {`{"type":"status","op":"neq","value":"2xx"}`, true}, {`{"type":"status","op":"lt","value":400}`, false},
		{`{"type":"responseTime","value":"200"}`, true}, {`{"type":"responseTime","value":""}`, false},
		{`{"type":"jsonPath","path":"$.a.b[0].c","value":"x1"}`, true}, {`{"type":"jsonPath","path":"a.b[-1].c","op":"notExists"}`, true}, {`{"type":"jsonPath","path":"$.a.b.length","value":2}`, true},
		{`{"type":"jsonPath","path":"$.n","value":"1.5"}`, true}, {`{"type":"jsonPath","path":"$.big","value":"123456789012345678901234567890"}`, true},
		{`{"type":"jsonPath","path":"$.a.b[0]","value":"{\"c\":\"x1\"}"}`, true}, {`{"type":"jsonPath","path":"$.a.b[0].c","op":"matches","value":"^x(?=1)"}`, true},
		{`{"type":"header","path":"x-a"}`, true}, {`{"type":"header","path":"x-b","op":"notExists"}`, true}, {`{"type":"bodyContains","value":"x1"}`, true}, {`{"type":"jsonPath","path":"$.n","op":"in","value":"1, 1.5"}`, true},
	} {
		var a model.Assertion
		if err := json.Unmarshal([]byte(c.js), &a); err != nil {
			t.Fatal(err)
		}
		if got := runAssertions([]model.Assertion{a}, res, &lazyJSON{body: res.Body}, nil)[0]; got.Pass != c.want {
			t.Errorf("%s: got %+v", c.js, got)
		}
	}
}

func TestFrozenValuesAreShared(t *testing.T) {
	f := tmpl.NewFrozen()
	expand := func() string {
		return (&tmpl.Ctx{Frozen: f}).Expand("{{$uuid}} {{$uuid}} {{$randomInt(1,1000000)}}")
	}
	a := expand()
	eq(t, "second host", expand(), a)
	if p := strings.Fields(a); p[0] == p[1] {
		t.Error("two uses of {{$uuid}} must differ")
	}
	c := func() string { return (&tmpl.Ctx{Frozen: f}).Expand("{{$requestId}}") }
	if c() == c() {
		t.Error("request ids must differ per host")
	}
}

func BenchmarkScript(b *testing.B) {
	sb := NewSandbox()
	r := &scriptRun{ctx: context.Background(), phase: "post", request: model.NewRequest(), scopes: scopes(), expand: func(s string) string { return s }, response: &Response{Status: 200, Body: []byte(`{"id":1}`)}}
	for b.Loop() {
		if out := sb.run("pm.test('ok', () => pm.expect(pm.response.json().id).to.equal(1))", r); !out.Tests[0].Pass {
			b.Fatal(out)
		}
	}
}

func TestExpectedValuesWithVariables(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fmt.Fprint(w, `{"to":"+49151","n":3}`) }))
	defer srv.Close()
	r := (&model.Request{URL: srv.URL, Assertions: []model.Assertion{
		{Type: "jsonPath", Path: "$.to", Op: "eq", Value: "{{recipient}}"}, {Type: "jsonPath", Path: "$.n", Op: "gt", Value: "{{min}}"}, {Type: "status", Value: "{{code}}"}}}).Normalize()
	sc := NewScopes(nil, nil, []model.KV{model.Pair("recipient", "+49151"), model.Pair("min", "5"), model.Pair("code", "200")})
	out := Execute(r, Options{Scopes: sc, KeepBody: true})
	if len(out.Checks) != 3 || !out.Checks[0].Pass || out.Checks[1].Pass || !out.Checks[2].Pass || out.Checks[1].Expected != "5" {
		t.Errorf("%+v", out.Checks)
	}
}
