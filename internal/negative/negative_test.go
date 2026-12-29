package negative

import (
	"strings"
	"testing"

	"apistorm/internal/contract"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

const description = `{"openapi":"3.0.0","info":{"title":"SMS"},"servers":[{"url":"https://sms.example.com/v1"}],"paths":{
"/messages":{"post":{"parameters":[{"name":"dry","in":"query","schema":{"type":"boolean"}},{"name":"X-Trace","in":"header","required":true,"schema":{"type":"string","minLength":3}}],
 "requestBody":{"required":true,"content":{"application/json":{"schema":{"$ref":"#/components/schemas/Send"}}}},"responses":{"202":{}}}},
"/messages/{id}":{"get":{"parameters":[{"name":"id","in":"path","required":true,"schema":{"type":"integer","minimum":1}},{"name":"page","in":"query","required":true,"schema":{"type":"integer","maximum":100}}],"responses":{"200":{}}}}},
"components":{"schemas":{"Send":{"type":"object","required":["to","text"],"additionalProperties":false,"properties":{
 "to":{"type":"string","pattern":"^\\+[0-9]{8,15}$"},"text":{"type":"string","minLength":1,"maxLength":5},"type":{"type":"string","enum":["text","flash"]},
 "ttl":{"type":"integer","minimum":60,"maximum":99999999999999999999},"tags":{"type":"array","maxItems":2,"items":{"type":"string"}},"note":{"type":"string","nullable":true},"at":{"type":"string","format":"date-time"}}}}}}`

func body(raw string) *model.Request {
	r := &model.Request{Name: "Send", Method: "POST", URL: "{{baseUrl}}/messages", Body: model.Body{Mode: "json", Raw: raw}, Auth: model.Auth{"type": "bearer", "token": "t"},
		Headers: []model.KV{model.Pair("X-Trace", "abc")}, Scripts: model.Scripts{Pre: "a", Post: "b"}, Extract: []model.Extract{{Var: "x"}}, Assertions: []model.Assertion{{Type: "jsonPath", Path: "$.id", Op: "exists"}}}
	return r.Normalize()
}

func list(l []Case) map[string]Case {
	out := map[string]Case{}
	for _, c := range l {
		n := c.Kind + " / " + c.Name
		if c.Guess {
			n += " ?"
		}
		out[n] = c
	}
	return out
}

func names(l []Case) string {
	var b strings.Builder
	for _, c := range l {
		b.WriteString(c.Kind + " / " + c.Name)
		if c.Guess {
			b.WriteString(" ?")
		}
		b.WriteByte('\n')
	}
	return b.String()
}

func TestDescribed(t *testing.T) {
	doc, _ := ojson.Parse([]byte(description))
	k, err := contract.New(doc)
	if err != nil {
		t.Fatal(err)
	}
	r := body(`{"to":"+4915123456","text":"hi","type":"text","ttl":{{ttl}},"tags":["a"],"note":"n","at":"2026-01-01T00:00:00Z"}`)
	got, described, cut := Generate(r, nil, k)
	if !described || cut {
		t.Fatal(described, cut)
	}
	m := list(got)
	for name, want := range map[string]string{
		"missing / without to":                                   `{"text":"hi","type":"text","ttl":{{ttl}},"tags":["a"],"note":"n","at":"2026-01-01T00:00:00Z"}`,
		"missing / to: null":                                     `{"to":null,"text"`,
		"value / to: letters instead of a phone number":          `{"to":"abcdefghij"`,
		"limit / text: 6 characters, the maximum is 5":           `"text":"string"`,
		"missing / text: empty text":                             `"text":""`,
		"type / text: a number instead of text":                  `"text":12345`,
		"value / type: a value that is not in the list":          `"type":"notInTheList"`,
		"type / ttl: text instead of a number":                   `"ttl":"abc"`,
		"limit / ttl: below the minimum of 60":                   `"ttl":59`,
		"limit / ttl: above the maximum of 99999999999999999999": `"ttl":100000000000000000000`,
		"type / ttl: a decimal number":                           `"ttl":1.5`,
		"limit / tags: 3 items, the maximum is 2":                `"tags":["string","string","string"]`,
		"type / tags[0]: a number instead of text":               `"tags":[12345]`,
		"value / at: a date that does not exist":                 `"at":"2026-02-30T00:00:00Z"`,
		"value / an unknown field":                               `"notDescribed":"x"`,
		"body / JSON that is cut off":                            `"at":"2026-01-01T00:00:00Z"`,
		"body / an empty object":                                 `{}`,
	} {
		c, found := m[name]
		if !found {
			t.Errorf("no case %q in\n%s", name, names(got))
			continue
		}
		have := strings.Join(strings.Fields(c.Request.Body.Raw), "")
		if !strings.Contains(have, want) {
			t.Errorf("%s: %s", name, have)
		}
	}
	for _, c := range got { // optional fields may be missing, and note may be null
		for _, bad := range []string{"without note", "note: null", "without type"} {
			if c.Name == bad {
				t.Errorf("%q is allowed by the description", bad)
			}
		}
		if c.Request.ID == r.ID || c.Request.Scripts.Post != "" || len(c.Request.Extract) > 0 || c.Request.Scripts.Pre != "a" {
			t.Errorf("%s keeps too much or too little: %+v", c.Name, c.Request)
		}
		if strings.Contains(c.Request.Body.Raw, "var") {
			t.Errorf("%s: %s", c.Name, c.Request.Body.Raw)
		}
	}
	if x := m["missing / without the header value X-Trace"]; x.Request == nil || len(x.Request.Headers) != 0 {
		t.Error("header")
	}
	if x := m["limit / header X-Trace: 2 characters, the minimum is 3"]; x.Request == nil || x.Request.Headers[0].Value != "st" {
		t.Error("short header", names(got))
	}
	if x := m["type / query dry: text instead of true or false"]; x.Request == nil || x.Request.Params[0].Value != "maybe" {
		t.Error("query")
	}
	if x := m["auth / without login"]; x.Request == nil || x.Request.Auth.Type() != "none" || x.Request.Assertions[0].Value != "401,403" {
		t.Error("auth")
	}
	if x := m["method / PATCH instead of POST"]; x.Request == nil || x.Request.Method != "PATCH" {
		t.Error("method")
	}
	if v := m["valid / correct request"].Request; v == nil || len(v.Assertions) != 2 || v.Assertions[1].Value != "2xx" || v.Body.Raw != r.Body.Raw {
		t.Error("the correct request changed")
	}

	g := &model.Request{Name: "Get", Method: "GET", URL: "https://sms.example.com/v1/messages/{{id}}?x=1", Params: []model.KV{model.Pair("page", "1")}}
	got, described, _ = Generate(g.Normalize(), nil, k)
	m = list(got)
	if x := m["type / path id: text instead of a number"]; !described || x.Request == nil || x.Request.URL != "https://sms.example.com/v1/messages/abc?x=1" {
		t.Error(described, names(got))
	}
	if x := m["limit / query page: above the maximum of 100"]; x.Request == nil || x.Request.Params[0].Value != "101" {
		t.Error(names(got))
	}
}

func TestWithoutDescription(t *testing.T) {
	r := body(`{"messages":[{"to":"{{phone}}","text":"say \"{{x}}\""}],"count":{{n}}}`)
	r.Headers = append(r.Headers, model.Pair("X-Api-Key", "k"))
	r.Params = []model.KV{model.Pair("v", "2")}
	got, described, _ := Generate(r, nil, nil)
	if described {
		t.Error("described")
	}
	m := list(got)
	for _, n := range []string{"missing / without the parameter v ?", "missing / without messages ?", "missing / without messages[0].to ?", "limit / messages[0].to: a phone number that is too short ?", "limit / messages: an empty list ?",
		"type / count: text instead of a number ?", "body / no body at all ?", "body / JSON that is cut off", "auth / with a wrong value in the header X-Api-Key", "auth / with a wrong token"} {
		if _, found := m[n]; !found {
			t.Errorf("no case %q in\n%s", n, names(got))
		}
	}
	if raw := m["type / count: text instead of a number ?"].Request.Body.Raw; !strings.Contains(raw, `"{{phone}}"`) || !strings.Contains(raw, `say \"{{x}}\"`) {
		t.Error(raw)
	}
	if raw := m["missing / without messages[0].to ?"].Request.Body.Raw; !strings.Contains(raw, `"count": {{n}}`) {
		t.Error(raw)
	}
	f := body("")
	f.Body = model.Body{Mode: "urlencoded", Form: []model.KV{model.Pair("to", "1"), model.Pair("text", "x")}}
	got, _, _ = Generate(f, nil, nil)
	if x := list(got)["missing / without to ?"]; x.Request == nil || len(x.Request.Body.Form) != 1 || len(f.Body.Form) != 2 {
		t.Error(names(got))
	}
	// a huge body stays within the limit
	b := body(`{` + strings.Repeat(`"a":1,`, 1) + strings.TrimSuffix(func() string {
		var s strings.Builder
		for i := range 200 {
			s.WriteString(`"f` + strings.Repeat("x", i) + `":"v",`)
		}
		return s.String()
	}(), ",") + `}`)
	if got, _, cut := Generate(b, nil, nil); !cut || len(got) != maxPerRequest {
		t.Error(len(got), cut)
	}
}
