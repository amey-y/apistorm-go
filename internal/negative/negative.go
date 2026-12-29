// Package negative makes wrong variants of a correct request, to find out whether an API refuses them:
// missing fields, wrong types, values beyond the limits, broken JSON, no login.
package negative

import (
	"encoding/json"
	"fmt"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"unicode/utf8"

	"apistorm/internal/contract"
	"apistorm/internal/convert"
	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

type obj = *ojson.Object

// Case is one wrong request.
type Case struct {
	Request *model.Request `json:"-"`
	ID      string         `json:"requestId"`
	Source  string         `json:"source"` // id of the correct request
	Kind    string         `json:"kind"`   // see Kinds
	Name    string         `json:"name"`
	Guess   bool           `json:"guess,omitempty"` // no description says that this is wrong
}

// Kinds in the order they are shown.
var Kinds = [][2]string{{"valid", "Correct request"}, {"missing", "Missing values"}, {"type", "Wrong types"}, {"limit", "Limits and lengths"}, {"value", "Values that are not allowed"}, {"body", "Broken body"}, {"auth", "Login"}, {"method", "Wrong method"}}

const maxPerRequest = 300

type maker struct {
	c      *contract.Contract // nil without a description
	col    *model.Collection
	r      *model.Request
	op     *convert.Operation
	out    []Case
	seen   map[string]bool
	cut    bool
	schema any // of the JSON body
	before map[string]bool
}

// Generate makes the wrong variants of a request. described reports whether the API description knows it.
func Generate(r *model.Request, col *model.Collection, c *contract.Contract) (cases []Case, described, cut bool) {
	m := &maker{c: c, col: col, r: r, seen: map[string]bool{}}
	if c != nil {
		m.op = c.Operation(r.Method, r.URL)
	}
	m.add("valid", "correct request", false, "", nil)
	m.params()
	m.body()
	m.auth()
	if m.op != nil {
		for _, x := range []string{"PATCH", "PUT", "GET"} {
			if !c.Describes(x, m.op.Path) {
				m.add("method", x+" instead of "+r.Method, false, "404,405,501", func(r *model.Request) { r.Method = x })
				break
			}
		}
	}
	return m.out, m.op != nil, m.cut
}

func (m *maker) add(kind, name string, guess bool, status string, change func(*model.Request)) {
	if len(m.out) >= maxPerRequest {
		m.cut = true
		return
	}
	if m.seen[name] {
		return
	}
	m.seen[name] = true
	q := m.r.Clone()
	q.ID, q.Rev = model.UUID(), 0
	q.Name, q.Folder = name, m.r.Name
	q.Extract, q.Scripts.Post, q.PostmanScripts, q.Compare = []model.Extract{}, "", nil, nil
	q.Description = ""
	on := model.Bool(true)
	if change == nil {
		// the checks of the request stay; without one for the status, it has to work
		if !slices.ContainsFunc(q.Assertions, func(a model.Assertion) bool { return a.Type == "status" && (a.Enabled == nil || *a.Enabled) }) {
			q.Assertions = append(q.Assertions, model.Assertion{Type: "status", Op: "eq", Value: "2xx", Enabled: on})
		}
	} else {
		if status == "" {
			status = "4xx"
		}
		q.Assertions = []model.Assertion{{Type: "status", Op: "eq", Value: model.Text(status), Name: "Refused with " + status, Enabled: on}, {Type: "status", Op: "neq", Value: "429", Name: "Not just the rate limit", Enabled: on}}
		change(q)
	}
	m.out = append(m.out, Case{Request: q, ID: q.ID, Source: m.r.ID, Kind: kind, Name: name, Guess: guess})
}

/* -------------------------------------------------------------- parameters */

func enabled(k model.KV) bool { return k.On() }

func without(l []model.KV, name string, fold bool) []model.KV {
	return slices.DeleteFunc(slices.Clone(l), func(k model.KV) bool { return k.Key == name || fold && strings.EqualFold(k.Key, name) })
}

func with(l []model.KV, name, value string, fold bool) []model.KV {
	return append(without(l, name, fold), model.Pair(name, value))
}

var pathVar = regexp.MustCompile(`\{([^{}]+)\}`)

func (m *maker) params() {
	if m.op == nil {
		for _, q := range m.r.Params {
			if enabled(q) {
				m.add("missing", "without the parameter "+q.Key, true, "", func(r *model.Request) { r.Params = without(r.Params, q.Key, false) })
			}
		}
		return
	}
	for _, p := range m.op.Params {
		name, in := ojson.String(p.V("name")), ojson.String(p.V("in"))
		schema := p.V("schema")
		if schema == nil {
			schema = p // Swagger 2 keeps the type in the parameter itself
		}
		var set func(*model.Request, string)
		var drop func(*model.Request)
		switch in {
		case "query":
			set = func(r *model.Request, v string) { r.Params = with(r.Params, name, v, false) }
			drop = func(r *model.Request) { r.Params = without(r.Params, name, false) }
		case "header":
			if engine.IsAuthHeader(name) {
				continue // see auth
			}
			set = func(r *model.Request, v string) { r.Headers = with(r.Headers, name, v, true) }
			drop = func(r *model.Request) { r.Headers = without(r.Headers, name, true) }
		case "formData":
			set = func(r *model.Request, v string) { r.Body.Form = with(r.Body.Form, name, v, false) }
			drop = func(r *model.Request) { r.Body.Form = without(r.Body.Form, name, false) }
		case "path":
			// the segment of the address that stands for the parameter
			segs, at := strings.Split(strings.Trim(m.op.Path, "/"), "/"), -1
			for i, s := range segs {
				if s == "{"+name+"}" {
					at = len(segs) - i
				}
			}
			if at < 0 {
				continue
			}
			set = func(r *model.Request, v string) {
				addr, query, has := strings.Cut(r.URL, "?")
				l := strings.Split(strings.TrimRight(addr, "/"), "/")
				if len(l) >= at {
					l[len(l)-at] = v
				}
				if r.URL = strings.Join(l, "/"); has {
					r.URL += "?" + query
				}
			}
		default:
			continue
		}
		if p.V("required") == true && drop != nil {
			m.add("missing", "without the "+in+" value "+name, false, "", drop)
		}
		s := m.c.Spec().Resolve(schema)
		for _, w := range m.wrongText(schema, s) {
			m.add(w.kind, fmt.Sprintf("%s %s: %s", in, name, w.name), false, "", func(r *model.Request) { set(r, w.value) })
		}
	}
}

type wrongText struct{ kind, name, value string }

// wrongText lists values that a parameter must not have. A parameter is always text, so types matter only for numbers and booleans.
func (m *maker) wrongText(schema any, s obj) []wrongText {
	var out []wrongText
	numeric := false
	switch ojson.String(s.V("type")) {
	case "integer", "number":
		numeric = true
		out = append(out, wrongText{"type", "text instead of a number", "abc"})
	case "boolean":
		out = append(out, wrongText{"type", "text instead of true or false", "maybe"})
	case "string":
	default:
		return nil
	}
	for _, w := range m.wrongValues(schema, s) {
		v := ojson.String(w.value)
		if _, isNumber := w.value.(json.Number); isNumber != numeric || v == "" && !numeric {
			continue
		}
		out = append(out, wrongText{w.kind, w.name, v})
	}
	return out
}

/* -------------------------------------------------------------------- body */

// Placeholders like {{n}} outside of quotes are no JSON. They travel as text and are put back at the end.
const mark = "\u27e6var\u27e7"

func protect(s string) string {
	var b strings.Builder
	quoted := false
	for i := 0; i < len(s); i++ {
		if quoted {
			if s[i] == '\\' && i+1 < len(s) {
				b.WriteByte(s[i])
				i++
			} else if s[i] == '"' {
				quoted = false
			}
		} else if s[i] == '"' {
			quoted = true
		} else if strings.HasPrefix(s[i:], "{{") {
			if end := strings.Index(s[i:], "}}"); end > 0 {
				j, _ := json.Marshal(mark + s[i:i+end+2] + mark)
				b.Write(j)
				i += end + 1
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

var marked = regexp.MustCompile(`"` + mark + `(\{\{.*?\}\})` + mark + `"`)

func render(v any) string {
	return marked.ReplaceAllStringFunc(ojson.Pretty(v), func(s string) string {
		in := marked.FindStringSubmatch(s)[1]
		var plain string
		if json.Unmarshal([]byte(`"`+in+`"`), &plain) == nil {
			return plain
		}
		return in
	})
}

func (m *maker) body() {
	b := &m.r.Body
	switch b.Mode {
	case "urlencoded", "formdata":
		if m.op != nil && slices.ContainsFunc(m.op.Params, func(p obj) bool { return p.V("in") == "formData" }) {
			return // done as parameters
		}
		schema := m.requestSchema("form")
		required := m.required(schema)
		for _, f := range b.Form {
			if !enabled(f) {
				continue
			}
			guess := schema == nil
			if !guess && !required[f.Key] {
				continue
			}
			m.add("missing", "without "+f.Key, guess, "", func(r *model.Request) { r.Body.Form = without(r.Body.Form, f.Key, false) })
			if f.Type != "file" {
				m.add("missing", f.Key+" is empty", true, "", func(r *model.Request) { r.Body.Form = with(r.Body.Form, f.Key, "", false) })
			}
		}
		return
	case "json":
	default:
		return
	}
	root, err := ojson.Parse([]byte(protect(b.Raw)))
	if err != nil {
		return
	}
	if m.schema = m.requestSchema("json"); m.schema != nil {
		m.before = map[string]bool{}
		for _, p := range m.c.Problems(m.schema, root) {
			m.before[p] = true
		}
	}
	raw := func(text string) func(*model.Request) { return func(r *model.Request) { r.Body.Raw = text } }
	m.walk(root, root, nil, m.schema, true, 0)
	needed := m.op != nil && (m.c.Spec().Resolve(m.op.Op.V("requestBody")).V("required") == true || slices.ContainsFunc(m.op.Params, func(p obj) bool { return p.V("in") == "body" && p.V("required") == true }))
	m.add("body", "no body at all", !needed, "", func(r *model.Request) { r.Body = model.Body{Mode: "none", Form: []model.KV{}} })
	m.add("body", "JSON that is cut off", false, "", raw(strings.TrimRight(strings.TrimSpace(render(root)), "}]")))
	if _, isObject := root.(obj); isObject {
		m.change("body", "a list instead of an object", []any{root})
		m.add("body", "an empty object", !m.breaks(ojson.New()), "", raw("{}"))
	}
	m.add("body", "sent as text/plain", true, "", func(r *model.Request) { r.Headers = with(r.Headers, "Content-Type", "text/plain", true) })
}

// requestSchema returns the schema of the body, or nil.
func (m *maker) requestSchema(kind string) any {
	if m.op == nil {
		return nil
	}
	for _, p := range m.op.Params {
		if p.V("in") == "body" {
			return p.V("schema")
		}
	}
	content, _ := m.c.Spec().Resolve(m.op.Op.V("requestBody")).V("content").(obj)
	for _, k := range keys(content) {
		if strings.Contains(strings.ToLower(k), kind) {
			if media, isObject := content.V(k).(obj); isObject {
				return media.V("schema")
			}
		}
	}
	return nil
}

// required collects the names an object needs, also those of allOf parts.
func (m *maker) required(schema any) map[string]bool {
	out := map[string]bool{}
	var walk func(any, int)
	walk = func(v any, depth int) {
		if m.c == nil || depth > 10 {
			return
		}
		s := m.c.Spec().Resolve(v)
		l, _ := s.V("required").([]any)
		for _, k := range l {
			out[ojson.String(k)] = true
		}
		all, _ := s.V("allOf").([]any)
		for _, x := range all {
			walk(x, depth+1)
		}
	}
	walk(schema, 0)
	return out
}

// property finds the schema of a field. Alternatives (oneOf, anyOf) give nil: what is right there depends on the rest.
func (m *maker) property(schema any, name string, depth int) any {
	if m.c == nil || schema == nil || depth > 10 {
		return nil
	}
	s := m.c.Spec().Resolve(schema)
	if props, isObject := s.V("properties").(obj); isObject && props.Has(name) {
		return props.V(name)
	}
	all, _ := s.V("allOf").([]any)
	for _, x := range all {
		if p := m.property(x, name, depth+1); p != nil {
			return p
		}
	}
	return nil
}

// breaks reports whether a body has problems that the correct one does not have.
func (m *maker) breaks(root any) bool {
	if m.schema == nil {
		return false
	}
	return slices.ContainsFunc(m.c.Problems(m.schema, root), func(p string) bool { return !m.before[p] })
}

// change adds a case with another body. With a description only what breaks it is certain.
// What it allows is not an error, except for phone numbers and empty texts, which descriptions often forget.
func (m *maker) change(kind, name string, next any) {
	breaks := m.breaks(next)
	if m.schema != nil && !breaks && !strings.Contains(name, "phone number") && !strings.HasSuffix(name, ": empty text") {
		return
	}
	text := render(next)
	m.add(kind, name, !breaks, "", func(r *model.Request) { r.Body.Raw = text })
}

// replace copies a value with one place changed. drop removes it.
func replace(v any, path ojson.Path, to any, drop bool) any {
	if len(path) == 0 {
		return to
	}
	switch x := v.(type) {
	case obj:
		out := ojson.New()
		for _, k := range x.Keys {
			if k != path[0] {
				out.Set(k, x.V(k))
			} else if len(path) > 1 || !drop {
				out.Set(k, replace(x.V(k), path[1:], to, drop))
			}
		}
		if len(path) == 1 && !drop && !x.Has(path[0].(string)) {
			out.Set(path[0].(string), to)
		}
		return out
	case []any:
		out := slices.Clone(x)
		if i := path[0].(int); i < len(out) {
			out[i] = replace(out[i], path[1:], to, drop)
		}
		return out
	}
	return v
}

// Fields with a phone number get cases of their own: this is what an SMS API has to look at most.
var phoneField = regexp.MustCompile(`(?i)^(to|msisdn|phone|phone_?numbers?|mobile|mobile_?(no|number)|numbers?|recipients?|destination|dest(ination)?_?addr(ess)?|da)$`)

func (m *maker) walk(root, v any, path ojson.Path, schema any, needed bool, depth int) {
	if depth > 6 || m.cut {
		return
	}
	name := strings.TrimPrefix(strings.TrimPrefix(path.String(), "$"), ".")
	put := func(kind, what string, to any) {
		m.change(kind, name+": "+what, replace(root, path, to, false))
	}
	if len(path) > 0 {
		if _, inObject := path[len(path)-1].(string); inObject {
			m.change("missing", "without "+name, replace(root, path, nil, true))
		}
		put("missing", "null", nil)
		switch x := v.(type) {
		case string:
			isVar := strings.HasPrefix(x, mark) // {{n}} without quotes is most likely a number
			if isVar {
				// the validator sees text here either way, so the type in the description decides
				of := ""
				if schema != nil {
					of = ojson.String(m.c.Spec().Resolve(schema).V("type"))
				}
				if text := render(replace(root, path, "abc", false)); of != "string" {
					m.add("type", name+": text instead of a number", of == "", "", func(r *model.Request) { r.Body.Raw = text })
				}
			} else {
				if next := replace(root, path, "", false); needed || m.schema == nil || m.breaks(next) {
					m.change("missing", name+": empty text", next)
				}
				put("type", "an object instead of text", ojson.New())
				put("type", "a number instead of text", json.Number("12345"))
			}
			last, _ := path[len(path)-1].(string)
			if i, inList := path[len(path)-1].(int); inList && i == 0 && len(path) > 1 {
				last, _ = path[len(path)-2].(string)
			}
			if phoneField.MatchString(last) {
				put("value", "letters instead of a phone number", "abcdefghij")
				put("limit", "a phone number that is too short", "12")
				put("limit", "a phone number that is too long", "1234567890123456789012345")
			}
		case json.Number:
			put("type", "text instead of a number", "abc")
			put("limit", "a negative number", json.Number("-1"))
		case bool:
			put("type", "text instead of true or false", "maybe")
		case []any:
			put("type", "text instead of a list", "abc")
			put("limit", "an empty list", []any{})
		case obj:
			put("type", "text instead of an object", "abc")
		}
		if schema != nil {
			for _, w := range m.wrongValues(schema, m.c.Spec().Resolve(schema)) {
				put(w.kind, w.name, w.value)
			}
		}
	}
	switch x := v.(type) {
	case obj:
		required := m.required(schema)
		for _, k := range x.Keys {
			m.walk(root, x.V(k), append(slices.Clone(path), k), m.property(schema, k, 0), required[k], depth+1)
		}
		// required fields that the request does not have cannot be removed, but an unknown one can be added
		if m.schema != nil {
			next := replace(root, append(slices.Clone(path), "notDescribed"), "x", false)
			if m.breaks(next) {
				where := "an unknown field"
				if name != "" {
					where = name + ": " + where
				}
				m.change("value", where, next)
			}
		}
	case []any:
		if len(x) > 0 {
			var items any
			if schema != nil {
				items = m.c.Spec().Resolve(schema).V("items")
			}
			m.walk(root, x[0], append(slices.Clone(path), 0), items, needed, depth+1)
		}
	}
}

type wrong struct {
	kind, name string
	value      any
}

func number(s obj, k string) (*big.Float, bool) {
	n, isNumber := s.V(k).(json.Number)
	if !isNumber {
		return nil, false
	}
	f, _, err := big.ParseFloat(n.String(), 10, 200, big.ToNearestEven)
	return f, err == nil
}

func plain(f *big.Float) json.Number { return json.Number(f.Text('f', -1)) }

// wrongValues lists values just outside of what a schema allows. Every one was checked against the schema.
func (m *maker) wrongValues(raw any, s obj) []wrong {
	var out []wrong
	add := func(kind, name string, v any) {
		if len(m.c.Problems(raw, v)) > 0 {
			out = append(out, wrong{kind, name, v})
		}
	}
	one := big.NewFloat(1)
	count := func(k string) (int, bool) {
		f, has := number(s, k)
		if !has {
			return 0, false
		}
		n, _ := f.Float64()
		return int(math.Min(n, 1e9)), true
	}
	if n, has := number(s, "minimum"); has {
		add("limit", "below the minimum of "+string(plain(n)), plain(new(big.Float).Sub(n, one)))
	}
	if n, has := number(s, "maximum"); has {
		add("limit", "above the maximum of "+string(plain(n)), plain(new(big.Float).Add(n, one)))
	}
	for _, k := range []string{"exclusiveMinimum", "exclusiveMaximum"} {
		if n, has := number(s, k); has {
			add("limit", "exactly the excluded "+string(plain(n)), plain(n))
		}
	}
	if s.V("type") == "integer" {
		add("type", "a decimal number", json.Number("1.5"))
	}
	fill := func(n int) string {
		base, _ := m.c.Spec().Sample(raw).(string)
		if base == "" || strings.Contains(base, "{{") {
			base = "a"
		}
		l := []rune(base)
		for len(l) < n {
			l = append(l, l[len(l)-1])
		}
		return string(l[:n])
	}
	if n, has := count("minLength"); has && n > 0 {
		if n == 1 {
			add("limit", "empty text", "")
		} else {
			add("limit", fmt.Sprintf("%d characters, the minimum is %d", n-1, n), fill(n-1))
		}
	}
	if n, has := count("maxLength"); has && n < 1_000_000 {
		add("limit", fmt.Sprintf("%d characters, the maximum is %d", n+1, n), fill(n+1))
	}
	if l, isList := s.V("enum").([]any); isList && len(l) > 0 {
		if _, text := l[0].(string); text {
			add("value", "a value that is not in the list", "notInTheList")
		} else {
			add("value", "a value that is not in the list", json.Number("987654321"))
		}
	}
	if p, has := s.V("pattern").(string); has {
		for _, v := range []string{"!", "???", "", " x ", "abc", "0"} {
			if len(m.c.Problems(raw, v)) > 0 && utf8.RuneCountInString(v) > 0 {
				add("value", "does not match the pattern "+p, v)
				break
			}
		}
	}
	if f := ojson.String(s.V("format")); f != "" {
		add("value", "not a valid "+f, "not-a-"+f)
		if f == "date-time" || f == "date" {
			add("value", "a date that does not exist", map[bool]string{true: "2026-02-30T00:00:00Z", false: "2026-02-30"}[f == "date-time"])
		}
	}
	if n, has := count("minItems"); has && n > 0 {
		l := make([]any, n-1)
		for i := range l {
			l[i] = m.c.Spec().Sample(s.V("items"))
		}
		add("limit", fmt.Sprintf("%d items, the minimum is %d", n-1, n), l)
	}
	if n, has := count("maxItems"); has && n < 2000 {
		l := make([]any, n+1)
		for i := range l {
			l[i] = m.c.Spec().Sample(s.V("items"))
		}
		add("limit", fmt.Sprintf("%d items, the maximum is %d", n+1, n), l)
	}
	return out
}

/* ------------------------------------------------------------------- login */

func (m *maker) auth() {
	const refused = "401,403"
	wrongAuth := func(name string, a model.Auth) {
		m.add("auth", name, false, refused, func(r *model.Request) { r.Auth = a })
	}
	a := engine.EffectiveAuth(m.r, m.col)
	none := model.Auth{"type": "none"}
	switch a.Type() {
	case "none":
	case "bearer", "oauth2", "jwt":
		wrongAuth("without login", none)
		wrongAuth("with a wrong token", model.Auth{"type": "bearer", "token": "wrong-token"})
	case "basic":
		wrongAuth("without login", none)
		wrongAuth("with a wrong password", model.Auth{"type": "basic", "username": a.S("username"), "password": "wrong-password"})
	case "apikey":
		wrongAuth("without login", none)
		wrongAuth("with a wrong key", model.Auth{"type": "apikey", "in": a.S("in"), "key": a.S("key"), "value": "wrong-key"})
	default:
		wrongAuth("without login", none)
	}
	for _, h := range m.r.Headers {
		if enabled(h) && engine.IsAuthHeader(h.Key) {
			m.add("auth", "without the header "+h.Key, false, refused, func(r *model.Request) { r.Headers = without(r.Headers, h.Key, true) })
			wrongValue := "wrong"
			if scheme, _, found := strings.Cut(string(h.Value), " "); found {
				wrongValue = scheme + " wrong"
			}
			m.add("auth", "with a wrong value in the header "+h.Key, false, refused, func(r *model.Request) { r.Headers = with(r.Headers, h.Key, wrongValue, true) })
		}
	}
}

func keys(o obj) []string {
	if o == nil {
		return nil
	}
	return o.Keys
}
