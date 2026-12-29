// Package contract checks replies against an OpenAPI or Swagger description and measures how much of it was tested.
package contract

import (
	"encoding/json"
	"fmt"
	"net/mail"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"apistorm/internal/convert"
	"apistorm/internal/ojson"
)

type obj = *ojson.Object

type operation struct {
	convert.Operation
	segs   []string
	params int // number of path parameters: fixed paths win over /{id}
	hits   map[string]int
	failed int
}

type Contract struct {
	mu    sync.Mutex
	spec  *convert.Spec
	bases []string
	ops   []*operation
}

func New(doc any) (*Contract, error) {
	if !convert.IsOpenAPI(doc) {
		return nil, fmt.Errorf("this is not an OpenAPI 3 or Swagger 2 document")
	}
	c := &Contract{spec: convert.NewSpec(doc)}
	d := c.spec.Doc
	add := func(raw string) {
		if u, err := url.Parse(strings.NewReplacer("{", "", "}", "").Replace(raw)); err == nil {
			c.bases = append(c.bases, strings.Trim(u.Path, "/"))
		}
	}
	add(c.spec.BaseURL())
	if l, isList := d.V("servers").([]any); isList {
		for _, s := range l {
			if o, isObject := s.(obj); isObject {
				add(ojson.String(o.V("url")))
			}
		}
	}
	c.bases = append(c.bases, "")
	for _, o := range c.spec.Operations() {
		c.ops = append(c.ops, &operation{Operation: o, segs: strings.Split(strings.Trim(o.Path, "/"), "/"), params: strings.Count(o.Path, "{"), hits: map[string]int{}})
	}
	return c, nil
}

func (o *operation) matches(path string) bool {
	segs := strings.Split(path, "/")
	if len(segs) != len(o.segs) {
		return false
	}
	for i, s := range o.segs {
		if a := strings.IndexByte(s, '{'); a >= 0 {
			b := strings.LastIndexByte(s, '}')
			if b < a || segs[i] == "" || !strings.HasPrefix(segs[i], s[:a]) || !strings.HasSuffix(segs[i], s[b+1:]) {
				return false
			}
		} else if s != segs[i] {
			return false
		}
	}
	return true
}

func (c *Contract) find(method, raw string) (op *operation, pathKnown bool) {
	u, err := url.Parse(raw)
	if err != nil {
		return nil, false
	}
	path := strings.Trim(u.Path, "/")
	for _, b := range c.bases {
		rest := path
		if b != "" {
			var found bool
			if rest, found = strings.CutPrefix(path, b+"/"); !found {
				continue
			}
		}
		for _, o := range c.ops {
			if o.matches(rest) {
				pathKnown = true
				if o.Method == method && (op == nil || o.params < op.params) {
					op = o
				}
			}
		}
		if op != nil {
			return op, true
		}
	}
	return nil, pathKnown
}

// Check returns what in a reply does not match the description.
func (c *Contract) Check(method, rawURL string, status int, contentType string, body []byte) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	op, known := c.find(method, rawURL)
	if op == nil {
		if known {
			return []string{method + " is not described for this address"}
		}
		return []string{"this address is not described"}
	}
	bad := c.check(op, status, contentType, body)
	if len(bad) > 0 {
		op.failed++
	}
	return bad
}

func (c *Contract) check(op *operation, status int, contentType string, body []byte) []string {
	code := strconv.Itoa(status)
	responses, _ := op.Op.V("responses").(obj)
	key := ""
	for _, k := range []string{code, code[:1] + "XX", code[:1] + "xx", "default"} {
		if responses.Has(k) {
			key = k
			break
		}
	}
	if key == "" {
		return []string{"status " + code + " is not described"}
	}
	op.hits[key]++
	res := c.spec.Resolve(responses.V(key))
	schema := res.V("schema") // Swagger 2
	if !c.spec.V2 {
		content, _ := res.V("content").(obj)
		if content.Len() == 0 {
			return nil
		}
		media := convert.JSONContent(content)
		if media == nil || !strings.Contains(strings.ToLower(contentType), "json") {
			mt, _, _ := strings.Cut(contentType, ";")
			mt = strings.ToLower(strings.TrimSpace(mt))
			for _, k := range content.Keys {
				want := strings.ToLower(k)
				if want == mt || want == "*/*" || strings.HasSuffix(want, "/*") && strings.HasPrefix(mt, strings.TrimSuffix(want, "*")) {
					return nil
				}
			}
			return []string{fmt.Sprintf("content type %q is not described, expected %s", mt, strings.Join(content.Keys, " or "))}
		}
		schema = media.V("schema")
	}
	if schema == nil {
		return nil
	}
	v, err := ojson.Parse(body)
	if err != nil {
		return []string{"the body is not valid JSON"}
	}
	x := &validator{spec: c.spec}
	x.check(nil, schema, v, 0)
	return x.out
}

/* ----------------------------------------------------------------- schema */

type validator struct {
	spec *convert.Spec
	out  []string
}

func (x *validator) add(p ojson.Path, format string, a ...any) {
	if len(x.out) < 50 {
		x.out = append(x.out, p.String()+" "+fmt.Sprintf(format, a...))
	}
}

func (x *validator) try(p ojson.Path, schema, v any, depth int) []string {
	y := &validator{spec: x.spec}
	y.check(p, schema, v, depth)
	return y.out
}

func typeOf(v any) string {
	switch n := v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case string:
		return "string"
	case []any:
		return "array"
	case json.Number:
		if f, err := n.Float64(); err == nil && f == float64(int64(f)) {
			return "integer"
		}
		return "number"
	}
	return "object"
}

func join(p ojson.Path, s any) ojson.Path { return append(p[:len(p):len(p)], s) }

var (
	uuidFormat = regexp.MustCompile(`(?i)^[0-9a-f]{8}(-[0-9a-f]{4}){3}-[0-9a-f]{12}$`)
	patterns   sync.Map
)

func (x *validator) check(p ojson.Path, raw, v any, depth int) {
	if raw == false {
		x.add(p, "is not allowed")
		return
	}
	s := x.spec.Resolve(raw)
	if s == nil || depth > 60 {
		return
	}
	if v == nil && s.V("nullable") == true {
		return
	}
	got := typeOf(v)
	var types []string
	switch t := s.V("type").(type) {
	case string:
		types = []string{t}
	case []any:
		for _, e := range t {
			types = append(types, ojson.String(e))
		}
	}
	if types != nil {
		fits := false
		for _, t := range types {
			fits = fits || t == got || t == "number" && got == "integer" || t == "file"
		}
		if !fits {
			x.add(p, "is %s, expected %s", got, strings.Join(types, " or "))
			return
		}
	}
	if l, has := s.V("enum").([]any); has {
		found := false
		for _, e := range l {
			found = found || ojson.Equal(e, v)
		}
		if !found {
			x.add(p, "is %s, expected one of %s", ojson.Compact(v), ojson.Compact(l))
		}
	}
	if c, has := s.Get("const"); has && !ojson.Equal(c, v) {
		x.add(p, "is %s, expected %s", ojson.Compact(v), ojson.Compact(c))
	}
	for _, e := range list(s.V("allOf")) {
		x.check(p, e, v, depth+1)
	}
	for _, k := range []string{"oneOf", "anyOf"} {
		l := list(s.V(k))
		if len(l) == 0 {
			continue
		}
		fits, closest := 0, []string(nil)
		for _, e := range l {
			if bad := x.try(p, e, v, depth+1); len(bad) == 0 {
				fits++
			} else if closest == nil || len(bad) < len(closest) {
				closest = bad
			}
		}
		if fits == 0 {
			x.add(p, "matches none of the %d described variants (closest: %s)", len(l), strings.Join(closest, "; "))
		} else if k == "oneOf" && fits > 1 {
			x.add(p, "matches %d of the described variants, expected exactly one", fits)
		}
	}
	if n, has := s.Get("not"); has && len(x.try(p, n, v, depth+1)) == 0 {
		x.add(p, "has a form that is excluded")
	}
	switch w := v.(type) {
	case string:
		x.text(p, s, w)
	case json.Number:
		x.number(p, s, w)
	case []any:
		if n, has := number(s, "minItems"); has && float64(len(w)) < n {
			x.add(p, "has %d items, expected at least %v", len(w), n)
		}
		if n, has := number(s, "maxItems"); has && float64(len(w)) > n {
			x.add(p, "has %d items, expected at most %v", len(w), n)
		}
		if s.V("uniqueItems") == true {
			seen := map[string]bool{}
			for _, e := range w {
				k := ojson.Canonical(e)
				if seen[k] {
					x.add(p, "contains %s twice", k)
					break
				}
				seen[k] = true
			}
		}
		if items := s.V("items"); items != nil {
			for i, e := range w {
				x.check(join(p, i), items, e, depth+1)
			}
		}
	case obj:
		for _, k := range list(s.V("required")) {
			if name := ojson.String(k); !w.Has(name) {
				if prop, _ := s.V("properties").(obj); x.spec.Resolve(prop.V(name)).V("writeOnly") != true {
					x.add(join(p, name), "is missing")
				}
			}
		}
		props, _ := s.V("properties").(obj)
		for _, k := range w.Keys {
			if props.Has(k) {
				x.check(join(p, k), props.V(k), w.V(k), depth+1)
			} else if extra, has := s.Get("additionalProperties"); has && extra != true {
				if extra == false {
					x.add(join(p, k), "is not described")
				} else {
					x.check(join(p, k), extra, w.V(k), depth+1)
				}
			}
		}
	}
}

func list(v any) []any { l, _ := v.([]any); return l }

func number(s obj, k string) (float64, bool) {
	n, isNumber := s.V(k).(json.Number)
	if !isNumber {
		return 0, false
	}
	f, err := n.Float64()
	return f, err == nil
}

func (x *validator) text(p ojson.Path, s obj, v string) {
	n := float64(utf8.RuneCountInString(v))
	if m, has := number(s, "minLength"); has && n < m {
		x.add(p, "has %v characters, expected at least %v", n, m)
	}
	if m, has := number(s, "maxLength"); has && n > m {
		x.add(p, "has %v characters, expected at most %v", n, m)
	}
	if pat, has := s.V("pattern").(string); has {
		re, found := patterns.Load(pat)
		if !found {
			c, _ := regexp.Compile(pat) // nil for JavaScript features that Go lacks: not checked
			re, _ = patterns.LoadOrStore(pat, c)
		}
		if r := re.(*regexp.Regexp); r != nil && !r.MatchString(v) {
			x.add(p, "%q does not match the pattern %s", v, pat)
		}
	}
	ok := true
	f := ojson.String(s.V("format"))
	switch f {
	case "uuid":
		ok = uuidFormat.MatchString(v)
	case "date-time":
		_, err := time.Parse(time.RFC3339, strings.Replace(strings.ToUpper(v), " ", "T", 1))
		ok = err == nil
	case "date":
		_, err := time.Parse("2006-01-02", v)
		ok = err == nil
	case "email":
		a, err := mail.ParseAddress(v)
		ok = err == nil && a.Address == v
	case "uri", "url":
		u, err := url.Parse(v)
		ok = err == nil && u.Scheme != ""
	}
	if !ok {
		x.add(p, "%q is not a valid %s", v, f)
	}
}

func (x *validator) number(p ojson.Path, s obj, v json.Number) {
	f, _ := v.Float64()
	min, hasMin := number(s, "minimum")
	max, hasMax := number(s, "maximum")
	switch {
	case hasMin && (f < min || f == min && s.V("exclusiveMinimum") == true):
		x.add(p, "is %s, the minimum is %v", v, min)
	case hasMax && (f > max || f == max && s.V("exclusiveMaximum") == true):
		x.add(p, "is %s, the maximum is %v", v, max)
	}
	if m, has := number(s, "exclusiveMinimum"); has && f <= m {
		x.add(p, "is %s, expected more than %v", v, m)
	}
	if m, has := number(s, "exclusiveMaximum"); has && f >= m {
		x.add(p, "is %s, expected less than %v", v, m)
	}
}

/* --------------------------------------------------------------- coverage */

type Operation struct {
	Method   string   `json:"method"`
	Path     string   `json:"path"`
	Name     string   `json:"name"`
	Tested   []string `json:"tested"`   // described statuses that were seen
	Untested []string `json:"untested"` // described statuses that were not
	Calls    int      `json:"calls"`
	Failed   int      `json:"failed"`
}

type Coverage struct {
	Operations []Operation `json:"operations"`
	Covered    int         `json:"covered"`
	Total      int         `json:"total"`
}

func (c *Contract) Coverage() *Coverage {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := &Coverage{Operations: []Operation{}, Total: len(c.ops)}
	for _, o := range c.ops {
		x := Operation{Method: o.Method, Path: o.Path, Name: ojson.String(o.Op.V("summary")), Tested: []string{}, Untested: []string{}, Failed: o.failed}
		if r, isObject := o.Op.V("responses").(obj); isObject {
			for _, k := range r.Keys {
				if n := o.hits[k]; n > 0 {
					x.Tested, x.Calls = append(x.Tested, k), x.Calls+n
				} else {
					x.Untested = append(x.Untested, k)
				}
			}
		}
		if x.Calls > 0 {
			out.Covered++
		}
		out.Operations = append(out.Operations, x)
	}
	return out
}

// Validate checks a value against a schema that contains no references.
func Validate(schema, v any) []string {
	x := &validator{spec: convert.NewSpec(ojson.New())}
	x.check(nil, ojson.From(schema), v, 0)
	return x.out
}

// Operation finds the description of a request. The address may still contain {{variables}}.
func (c *Contract) Operation(method, raw string) *convert.Operation {
	if rest, found := strings.CutPrefix(raw, "{{"); found { // {{baseUrl}}/messages
		if i := strings.Index(rest, "}}"); i >= 0 {
			raw = rest[i+2:]
		}
	}
	raw, _, _ = strings.Cut(raw, "?")
	raw = strings.NewReplacer("{", "", "}", "", " ", "", "%", "").Replace(raw)
	if op, _ := c.find(method, raw); op != nil {
		return &op.Operation
	}
	return nil
}

// Describes reports whether an address is described with this method.
func (c *Contract) Describes(method, path string) bool {
	for _, o := range c.ops {
		if o.Path == path && o.Method == method {
			return true
		}
	}
	return false
}

func (c *Contract) Spec() *convert.Spec { return c.spec }

// Problems checks a value, for example the body of a request, against a schema of the description.
func (c *Contract) Problems(schema, v any) []string {
	x := &validator{spec: c.spec}
	x.check(nil, schema, v, 0)
	return x.out
}
