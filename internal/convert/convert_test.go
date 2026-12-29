package convert

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/dop251/goja"

	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/tmpl"
)

func eq(t *testing.T, what string, got, want any) {
	t.Helper()
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("%s:\n got %v\nwant %v", what, got, want)
	}
}

func curl(t *testing.T, s string) *model.Request {
	t.Helper()
	r, err := ParseCurl(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func pairs(l []model.KV) (s string) {
	for _, x := range l {
		s += x.Key + "=" + string(x.Value) + ";"
	}
	return s
}

func compact(t *testing.T, s string) string {
	t.Helper()
	v, err := ojson.Parse([]byte(s))
	if err != nil {
		t.Fatalf("%v in %s", err, s)
	}
	return ojson.Compact(v)
}

func detect(t *testing.T, s string) *Imported {
	t.Helper()
	r, err := Detect(s, "")
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestParseCurl(t *testing.T) {
	r := curl(t, `curl -X POST 'https://api.example.com/v1/users?page=2&q=a%20b' \
    -H 'Content-Type: application/json' -H "Authorization: Bearer abc123" \
    --data-raw '{"name":"Ann","tags":["x"]}' -k --compressed`)
	eq(t, "request", r.Method+" "+r.URL+" "+pairs(r.Params), "POST https://api.example.com/v1/users page=2;q=a b;")
	eq(t, "auth", r.Auth.Type()+r.Auth.S("token"), "bearerabc123")
	eq(t, "body", r.Body.Mode+compact(t, r.Body.Raw), `json{"name":"Ann","tags":["x"]}`)
	eq(t, "insecure", r.Settings.Insecure, true)
	eq(t, "headers that ApiStorm adds itself", len(r.Headers), 0)

	r = curl(t, "curl ^\"https://example.com/api^?a=1^&b=2^\" ^\n  -H ^\"accept: application/json^\" ^\n  --data-raw ^\"^{^\\^\"k^\\^\":^\\^\"v^\\^\"^}^\"")
	eq(t, "Windows", r.URL+" "+pairs(r.Params)+compact(t, r.Body.Raw), `https://example.com/api a=1;b=2;{"k":"v"}`)

	r = curl(t, "curl -sSL -u bob:s3c:ret -d 'a=1' -d 'b=two words' https://x.io/form")
	eq(t, "form", r.Method+r.Auth.S("password")+r.Body.Mode+pairs(r.Body.Form), "POSTs3c:returlencodeda=1;b=two words;")
	r = curl(t, "curl -G https://x.io/s -d q=test")
	eq(t, "-G", r.Method+pairs(r.Params), "GETq=test;")
	r = curl(t, "curl https://x.io/up -F name=joe -F 'file=@/tmp/a.png;type=image/png'")
	eq(t, "multipart", r.Body.Mode+r.Body.Form[1].Type+r.Body.Form[1].FileName, "formdatafilea.png")
	r = curl(t, `curl -XPUT -HX-A:1 https://x.io --json '{"m":"it'\''s"}' -m 2.5 --http1.1`)
	eq(t, "attached values", fmt.Sprint(r.Method, pairs(r.Headers), compact(t, r.Body.Raw), r.Settings.TimeoutMs, r.Settings.HTTPVersion), `PUTX-A=1;Accept=application/json;{"m":"it's"}25001.1`)
	r = curl(t, `curl https://x.io -d $'{"t":"caf\u00e9\n"}'`)
	if !strings.Contains(r.Body.Raw, "café") {
		t.Errorf("$'..' quoting: %q", r.Body.Raw)
	}
	for _, bad := range []string{"wget x", "curl", "curl 'abc", `curl "abc`} {
		if _, err := ParseCurl(bad); err == nil {
			t.Errorf("%q must fail", bad)
		}
	}
	parts := SplitCurls("curl https://a.com/1\n\ncurl -X POST https://a.com/2 \\\n  -d 'x=1'\ncurl https://a.com/3")
	if len(parts) != 3 || !strings.Contains(parts[1], "x=1") {
		t.Errorf("split: %q", parts)
	}
}

func TestCurlRoundTrip(t *testing.T) {
	src := &model.Request{Method: "PUT", URL: "https://h.io/x", Headers: []model.KV{model.Pair("X-A", "it's $HOME `x`")}, Body: model.Body{Mode: "json", Raw: `{"a":"it's"}`}, Auth: model.Auth{"type": "none"}}
	p, err := engine.Prepare(src.Normalize(), &tmpl.Ctx{}, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	r := curl(t, ToCurl(p, false, false))
	eq(t, "round trip", r.Method+pairs(r.Headers)+compact(t, r.Body.Raw), `PUTX-A=it's $HOME `+"`x`"+`;{"a":"it's"}`)
}

const shop = `{"info":{"name":"Shop","schema":"https://schema.getpostman.com/json/collection/v2.1.0/collection.json"},
 "variable":[{"key":"base","value":"https://shop.io"},{"key":"n","value":5}],"auth":{"type":"bearer","bearer":[{"key":"token","value":"{{tok}}"}]},
 "item":[{"name":"Orders","auth":{"type":"basic","basic":{"username":"u","password":"p"}},"event":[{"listen":"prerequest","script":{"exec":["const x = 1;"]}}],
  "item":[{"name":"Create order","event":[{"listen":"test","script":{"exec":["pm.test(\"ok\", () => pm.response.to.have.status(201));","pm.environment.set(\"orderId\", pm.response.json().data.id);"]}},{"listen":"prerequest","script":{"exec":"const x = 2;"}}],
   "request":{"method":"POST","header":[{"key":"X-K","value":"1"},{"key":"Off","value":"1","disabled":true}],"url":{"raw":"{{base}}/orders/:id?x=1","query":[{"key":"x","value":"1"}],"variable":[{"key":"id","value":""}]},"body":{"mode":"raw","raw":"{\"a\":1}","options":{"raw":{"language":"json"}}}}},
   {"name":"Sub","item":[{"name":"Plain","request":"https://shop.io/p?a=b"}]}]}]}`

func TestPostman(t *testing.T) {
	c := detect(t, shop).Collection
	if len(c.Requests) != 2 {
		t.Fatalf("%d requests", len(c.Requests))
	}
	r := c.Requests[0]
	eq(t, "request", strings.Join([]string{r.Folder, r.URL, pairs(r.Params), r.Body.Mode, c.Auth.Type(), string(c.Variables[1].Value)}, " "), "Orders {{base}}/orders/{{id}} x=1; json bearer 5")
	eq(t, "auth of the folder", r.Auth.S("username"), "u")
	eq(t, "disabled header", len(model.Enabled(r.Headers)), 1)
	eq(t, "nested folder", c.Requests[1].Folder+c.Requests[1].URL+pairs(c.Requests[1].Params), "Orders / Subhttps://shop.io/pa=b;")
	if !strings.Contains(r.Scripts.Post, "to.have.status(201)") || !strings.Contains(r.Scripts.Pre, "x = 1") || !strings.Contains(r.Scripts.Pre, "x = 2") {
		t.Errorf("scripts: %+v", r.Scripts)
	}
	// both scripts declare x; that must not clash
	if _, err := goja.Compile("", "(async()=>{"+r.Scripts.Pre+"\n})", false); err != nil {
		t.Error(err)
	}
	r.Assertions = []model.Assertion{{Type: "status", Value: "2xx"}, {Type: "jsonPath", Path: "$.a['b-c'][0]", Op: "eq", Value: "1"}}
	out := ojson.Pretty(ToPostman(c))
	again := detect(t, out).Collection
	eq(t, "round trip", len(again.Requests), 2)
	b := again.Requests[0]
	eq(t, "round trip request", strings.Join([]string{b.Folder, b.URL, pairs(b.Params), b.Body.Raw, b.Auth.Type()}, " "), `Orders {{base}}/orders/{{id}} x=1; {"a":1} basic`)
	eq(t, "round trip folder", again.Requests[1].Folder, "Orders / Sub")
	if !strings.Contains(b.Scripts.Post, `pm.response.json().a["b-c"][0]`) {
		t.Errorf("checks are not exported: %s", b.Scripts.Post)
	}
	env := detect(t, `{"name":"QA","values":[{"key":"k","value":"v","type":"secret","enabled":true},{"key":"o","value":"","enabled":false}],"_postman_variable_scope":"environment"}`).Environment
	eq(t, "environment", fmt.Sprint(env.Name, env.Variables[0].Secret, env.Variables[0].On(), env.Variables[1].On()), "QAtrue true false")
	eq(t, "environment round trip", detect(t, ojson.Compact(EnvironmentToPostman(env))).Environment.Variables[0].Secret, true)
}

const petstore = `openapi: "3.0.0"
info:
  version: 1.0.0
  title: Swagger Petstore   # trailing comment
  description: >
    A sample API that uses a petstore
    as an example.
servers:
  - url: http://petstore.swagger.io/{v}
    variables: {v: {default: v1}}
paths:
  /pets:
    get:
      summary: List all pets
      tags:
      - pets
      parameters:
        - {name: limit, in: query, schema: {type: integer, maximum: 100}}
      responses:
        '200': {description: ok}
    post:
      summary: Create a pet
      requestBody:
        content:
          application/json:
            schema:
              $ref: '#/components/schemas/Pet'
      responses:
        201:
          description: Null response
  /pets/{petId}:
    parameters:
      - name: petId
        in: path
        required: true
        schema: &idSchema
          type: string
          example: abc-1
    get:
      parameters:
        - {name: petId, in: path, required: true, schema: {type: string, example: override}}
      responses: {'200': {description: ok}}
components:
  securitySchemes: {k: {type: apiKey, in: header, name: X-Key}}
  schemas:
    Base: &base
      type: object
      required: [id]
    Pet:
      <<: *base
      properties:
        zeta: {type: integer, minimum: 3}
        name: {type: string, example: Rex}
        parent: {$ref: '#/components/schemas/Pet'}
        notes:
          type: string
          example: |
            line one
              indented
`

func TestOpenAPI(t *testing.T) {
	r := detect(t, petstore)
	c := r.Collection
	eq(t, "source", r.Source, "OpenAPI 3.0.0 (YAML)")
	eq(t, "order and names", c.Requests[0].Name+", "+c.Requests[1].Name+", "+c.Requests[2].Name, "List all pets, Create a pet, GET /pets/{petId}")
	eq(t, "url", c.Requests[2].URL, "{{baseUrl}}/pets/{{petId}}")
	eq(t, "variables", pairs(c.Variables), "baseUrl=http://petstore.swagger.io/v1;apiKey=;petId=override;")
	eq(t, "auth", c.Auth.Type()+c.Auth.S("key"), "apikeyX-Key")
	eq(t, "status", c.Requests[1].Assertions[0].Value, "201")
	eq(t, "optional parameter is off", c.Requests[0].Params[0].On(), false)
	raw := c.Requests[1].Body.Raw
	if !strings.HasPrefix(raw, "{\n  \"zeta\": 3,\n  \"name\": \"Rex\",\n  \"parent\": {") || !strings.Contains(raw, `line one\n  indented`) {
		t.Errorf("sample body keeps the order of the schema: %s", raw)
	}
	spec := ToOpenAPI(c)
	for _, conv := range []func(any) (string, error){ToYAML, func(v any) (string, error) { return ojson.Pretty(v), nil }} {
		text, err := conv(spec)
		if err != nil {
			t.Fatal(err)
		}
		again := detect(t, text).Collection
		eq(t, "round trip", len(again.Requests), 3)
		eq(t, "round trip status", again.Requests[1].Assertions[0].Value, "201")
		eq(t, "round trip path", again.Requests[2].URL, "{{baseUrl}}/pets/{{petId}}")
	}
	sw := detect(t, `{"swagger":"2.0","info":{"title":"S"},"host":"a.io","basePath":"/v2/","schemes":["http"],"paths":{"/f":{"post":{"parameters":[{"in":"body","name":"b","schema":{"type":"object","properties":{"q":{"type":"boolean"}}}}],"responses":{}}}}}`).Collection
	eq(t, "Swagger 2", string(sw.Variables[0].Value)+compact(t, sw.Requests[0].Body.Raw), `http://a.io/v2{"q":true}`)
}

func TestYAMLKeepsValues(t *testing.T) {
	src := `{"s":"yes","n":"0123","d":"2026-01-01","nul":"null","t":"1e3","e":"","m":"a\nb\n","tr":" x ","c":"a: b # c","big":9007199254740993,"f":1.5,"b":true,"z":null,"l":[],"o":{},"nested":[{"a":[1,[2]]}],"star":"*x","u":"héllo ₹"}`
	v, _ := ojson.Parse([]byte(src))
	y, err := ToYAML(v)
	if err != nil {
		t.Fatal(err)
	}
	back, err := ParseYAML([]byte(y))
	if err != nil {
		t.Fatalf("%v\n%s", err, y)
	}
	eq(t, "round trip", ojson.Compact(back), src)
	if _, err := ParseYAML([]byte("a: [1, 2\nb: 3")); err == nil {
		t.Error("broken YAML must fail")
	}
}

func TestHARAndOwnFormats(t *testing.T) {
	c := detect(t, `{"log":{"entries":[{"request":{"method":"POST","url":"https://a.io/x?y=1","headers":[{"name":":authority","value":"a.io"},{"name":"X-T","value":"1"}],"queryString":[{"name":"y","value":"1"}],"postData":{"mimeType":"application/json","text":"{\"q\":1}"}}}]}}`).Collection
	r := c.Requests[0]
	eq(t, "HAR", r.URL+pairs(r.Params)+pairs(r.Headers)+r.Body.Mode, "https://a.io/xy=1;X-T=1;json")
	w := detect(t, `{"format":"apistorm-workspace","version":1,"collections":[{"id":"1","name":"C","requests":[{"id":"r","name":"R","url":"u","ws":{"draft":"x"}}]}],"globals":[{"key":"g","value":"1","enabled":true}],"presets":[{"id":"p"}]}`)
	eq(t, "backup", fmt.Sprint(w.Kind, len(w.Workspace.Collections), string(w.Workspace.Collections[0].Requests[0].WS), len(w.Workspace.Presets)), `workspace1{"draft":"x"}1`)
	for _, bad := range []string{"", "hello world", "{", "[1]", `{"a":1}`, "- a\n- b"} {
		if _, err := Detect(bad, "x.txt"); err == nil {
			t.Errorf("%q must fail", bad)
		}
	}
}

var module = regexp.MustCompile(`(?m)^import .*$`)

func TestK6IsValidJavaScript(t *testing.T) {
	r := new(model.Request)
	if err := json.Unmarshal([]byte(`{"name":"Login","method":"POST","url":"{{base}}/login?z=1","params":[{"key":"p q","value":"{{x}}"}],"auth":{"type":"basic","username":"{{u}}","password":"p"},
		"body":{"mode":"json","raw":"{\"id\":\"{{$uuid}}\",\"n\":{{$randomInt(1, 5)}},\"t\":\"`+"`${x}`"+`\\\\\"}"},
		"assertions":[{"type":"status","value":"2xx, 404"},{"type":"jsonPath","path":"$.a[0]['b.c']","op":"gte","value":3},{"type":"header","path":"x-id"},{"type":"responseTime","value":"100"}],
		"extract":[{"var":"token","from":"json","path":"$.token"},{"var":"r","from":"regex","path":"a/(b)"}]}`), r); err != nil {
		t.Fatal(err)
	}
	cfg := model.DefaultRun()
	cfg.TPS, cfg.RampUpSec, cfg.ThinkTimeMs = 20, 10, 5
	cfg.Thresholds = []model.Threshold{{Metric: "p95", Op: "<", Value: 300}, {Metric: "errorRate", Op: "<", Value: 1}}
	cfg.Data.Rows = []map[string]any{{"x": "1"}}
	s := ToK6(K6{Name: "T", Requests: []*model.Request{r.Normalize()}, Environment: &model.Environment{Variables: []model.KV{model.Pair("base", "https://x.io")}}, Config: cfg})
	for _, want := range []string{"ramping-arrival-rate", `"p(95)<300"`, `"rate<0.01"`, "${v[\"base\"] ?? ''}/login", `dyn("uuid")`, `dyn("randomInt", "1", "5")`, `v["token"]`, `/^(2\d\d|404)$/`, `r.json("a.0.b\\.c")`, "`${v[\"u\"] ?? ''}:p`"} {
		if !strings.Contains(s, want) {
			t.Errorf("missing %s in\n%s", want, s)
		}
	}
	code := strings.NewReplacer("export const", "const", "export default function", "function main").Replace(module.ReplaceAllString(s, ""))
	if _, err := goja.Compile("k6.js", code, true); err != nil {
		t.Errorf("%v\n%s", err, s)
	}
}

func TestCodeForEveryLanguage(t *testing.T) {
	r := (&model.Request{Method: "POST", URL: "https://x.io/a", Headers: []model.KV{model.Pair("A", "it's \"b\"")}, Body: model.Body{Mode: "json", Raw: `{"a":1}`}, Auth: model.Auth{"type": "basic", "username": "u", "password": "p"}}).Normalize()
	form := r.Clone()
	form.Body = model.Body{Mode: "formdata", Form: []model.KV{model.Pair("k", "v"), {Key: "f", Type: "file", FileName: "a.csv"}}}
	for _, raw := range []bool{false, true} {
		for _, req := range []*model.Request{r, form} {
			p, err := engine.Prepare(req, &tmpl.Ctx{Raw: raw}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, l := range Languages {
				code, err := Code(l.ID, p, true)
				if err != nil || !strings.Contains(code, "https://x.io/a") {
					t.Errorf("%s: %v %s", l.ID, err, code)
				}
				if l.ID == "fetch" {
					if _, err := goja.Compile("", "(async () => {"+code+"\n})", true); err != nil {
						t.Errorf("fetch: %v\n%s", err, code)
					}
				}
			}
		}
	}
}
