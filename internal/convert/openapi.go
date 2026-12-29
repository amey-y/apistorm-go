package convert

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

var httpMethods = []string{"get", "post", "put", "patch", "delete", "head", "options"}

func IsOpenAPI(o any) bool {
	d := asObj(o)
	return d != nil && (d.Has("openapi") || d.Has("swagger")) && asObj(d.V("paths")) != nil
}

// Spec resolves references inside an OpenAPI or Swagger document.
type Spec struct {
	Doc obj
	V2  bool
}

func NewSpec(doc any) *Spec {
	d := asObj(doc)
	return &Spec{Doc: d, V2: d.Has("swagger")}
}

// Resolve follows $ref. Unknown, external and circular references give nil.
func (s *Spec) Resolve(v any) obj {
	o := asObj(v)
	for range 20 {
		ref, ok := o.Get("$ref")
		if !ok {
			return o
		}
		path, local := strings.CutPrefix(asStr(ref), "#/")
		if !local {
			return nil
		}
		var cur any = s.Doc
		for _, p := range strings.Split(path, "/") {
			cur = asObj(cur).V(strings.NewReplacer("~1", "/", "~0", "~", "%7B", "{", "%7D", "}").Replace(p))
		}
		if o = asObj(cur); o == nil {
			return nil
		}
	}
	return nil
}

func num(n int64) json.Number { return json.Number(strconv.FormatInt(n, 10)) }

// Sample invents a value that fits the schema.
func (s *Spec) Sample(schema any) any { return s.sample(schema, 0) }

func (s *Spec) sample(schema any, depth int) any {
	o := s.Resolve(schema)
	if o == nil {
		return nil
	}
	if depth > 8 {
		return ojson.New()
	}
	if v, ok := o.Get("example"); ok {
		return v
	}
	if l := asList(o.V("examples")); len(l) > 0 {
		return l[0]
	}
	for _, k := range []string{"default", "const"} {
		if v, ok := o.Get(k); ok {
			return v
		}
	}
	if l := asList(o.V("enum")); len(l) > 0 {
		return l[0]
	}
	if all := asList(o.V("allOf")); len(all) > 0 {
		out := ojson.New()
		for _, x := range append(append([]any{}, all...), ojson.Of("properties", o.V("properties"))) {
			if part := asObj(s.sample(x, depth+1)); part != nil {
				for _, k := range part.Keys {
					out.Set(k, part.V(k))
				}
			}
		}
		return out
	}
	for _, k := range []string{"oneOf", "anyOf"} {
		if l := asList(o.V(k)); len(l) > 0 {
			return s.sample(l[0], depth+1)
		}
	}
	switch schemaType(o) {
	case "object":
		out := ojson.New()
		if props := asObj(o.V("properties")); props != nil {
			for _, k := range props.Keys {
				if s.Resolve(props.V(k)).V("readOnly") != true {
					out.Set(k, s.sample(props.V(k), depth+1))
				}
			}
		}
		return out
	case "array":
		if o.V("items") == nil {
			return []any{}
		}
		return []any{s.sample(o.V("items"), depth+1)}
	case "integer", "number":
		if v, ok := o.V("minimum").(json.Number); ok {
			return v
		}
		return num(0)
	case "boolean":
		return true
	case "null":
		return nil
	}
	switch asStr(o.V("format")) {
	case "date-time":
		return "2026-01-01T00:00:00Z"
	case "date":
		return "2026-01-01"
	case "email":
		return "user@example.com"
	case "uuid":
		return "{{$uuid}}"
	case "uri", "url":
		return "https://example.com"
	}
	return "string"
}

func schemaType(o obj) string {
	switch t := o.V("type").(type) {
	case string:
		return t
	case []any:
		for _, x := range t {
			if x != "null" {
				return asStr(x)
			}
		}
		return "null"
	}
	if o.Has("properties") {
		return "object"
	}
	if o.Has("items") {
		return "array"
	}
	return "string"
}

func firstValue(v any) any {
	if o := asObj(v); o.Len() > 0 {
		return o.V(o.Keys[0])
	}
	return nil
}

func (s *Spec) paramValue(p obj) string {
	schema := s.Resolve(p.V("schema"))
	cands := []any{p.V("example"), field(s.Resolve(firstValue(p.V("examples"))), "value"), schema.V("example"), schema.V("default")}
	if l := asList(schema.V("enum")); len(l) > 0 {
		cands = append(cands, l[0])
	}
	for _, c := range append(cands, p.V("default")) {
		if c != nil {
			return asStr(c)
		}
	}
	return ""
}

// BaseURL is the address of the first server.
func (s *Spec) BaseURL() string {
	if s.V2 {
		scheme, host := "https", asStr(s.Doc.V("host"))
		if l := asList(s.Doc.V("schemes")); len(l) > 0 {
			scheme = asStr(l[0])
		}
		if host == "" {
			host = "localhost"
		}
		return strings.TrimSuffix(scheme+"://"+host+asStr(s.Doc.V("basePath")), "/")
	}
	var server any
	if l := asList(s.Doc.V("servers")); len(l) > 0 {
		server = l[0]
	}
	base := asStr(field(server, "url"))
	if vars := asObj(field(server, "variables")); vars != nil {
		for _, k := range vars.Keys {
			base = strings.ReplaceAll(base, "{"+k+"}", asStr(field(vars.V(k), "default")))
		}
	}
	return strings.TrimSuffix(base, "/")
}

func (s *Spec) auth() (model.Auth, []model.KV) {
	schemes := asObj(field(s.Doc, "components", "securitySchemes"))
	if s.V2 {
		schemes = asObj(s.Doc.V("securityDefinitions"))
	}
	if schemes != nil {
		for _, k := range schemes.Keys {
			sch := s.Resolve(schemes.V(k))
			t, scheme := asStr(sch.V("type")), strings.ToLower(asStr(sch.V("scheme")))
			switch {
			case t == "http" && scheme == "bearer", t == "oauth2", t == "openIdConnect":
				return model.Auth{"type": "bearer", "token": "{{token}}"}, []model.KV{secret("token")}
			case t == "http" && scheme == "basic", t == "basic":
				return model.Auth{"type": "basic", "username": "{{username}}", "password": "{{password}}"}, []model.KV{model.Pair("username", ""), secret("password")}
			case t == "apiKey":
				in := "header"
				if asStr(sch.V("in")) == "query" {
					in = "query"
				}
				return model.Auth{"type": "apikey", "key": asStr(sch.V("name")), "value": "{{apiKey}}", "in": in}, []model.KV{secret("apiKey")}
			}
		}
	}
	return model.Auth{"type": "none"}, nil
}

func secret(k string) model.KV { v := model.Pair(k, ""); v.Secret = true; return v }

var (
	pathParam = regexp.MustCompile(`\{([^{}]+)\}`)
	success   = regexp.MustCompile(`^2\d\d$`)
)

// Operation is one method of one path, with its parameters resolved.
type Operation struct {
	Method, Path string
	Op           obj
	Params       []obj
}

func (s *Spec) Operations() []Operation {
	var out []Operation
	paths := asObj(s.Doc.V("paths"))
	for _, p := range paths.Keys {
		item := s.Resolve(paths.V(p))
		for _, m := range httpMethods {
			op := asObj(item.V(m))
			if op == nil {
				continue
			}
			o := Operation{Method: strings.ToUpper(m), Path: p, Op: op}
			at := map[string]int{} // an operation's parameter replaces the one of the path
			for _, x := range append(append([]any{}, asList(item.V("parameters"))...), asList(op.V("parameters"))...) {
				if prm := s.Resolve(x); prm != nil {
					k := asStr(prm.V("in")) + ":" + asStr(prm.V("name"))
					if i, dup := at[k]; dup {
						o.Params[i] = prm
						continue
					}
					at[k] = len(o.Params)
					o.Params = append(o.Params, prm)
				}
			}
			out = append(out, o)
		}
	}
	return out
}

// JSONContent finds the JSON media type of a content object.
func JSONContent(content any) obj {
	if c := asObj(content); c != nil {
		for _, k := range c.Keys {
			if strings.Contains(k, "json") {
				return asObj(c.V(k))
			}
		}
	}
	return nil
}

func (s *Spec) ToCollection() *model.Collection {
	c := &model.Collection{Name: asStr(field(s.Doc, "info", "title")), Description: asStr(field(s.Doc, "info", "description")), Variables: []model.KV{model.Pair("baseUrl", s.BaseURL())}}
	if c.Name == "" {
		c.Name = "OpenAPI import"
	}
	var vars []model.KV
	c.Auth, vars = s.auth()
	c.Variables = append(c.Variables, vars...)
	known := map[string]bool{"baseUrl": true}
	for _, op := range s.Operations() {
		r := &model.Request{Method: op.Method, URL: "{{baseUrl}}" + pathParam.ReplaceAllString(op.Path, "{{$1}}"), Description: asStr(op.Op.V("description"))}
		for _, n := range []string{asStr(op.Op.V("summary")), asStr(op.Op.V("operationId")), op.Method + " " + op.Path} {
			if r.Name == "" {
				r.Name = n
			}
		}
		if t := asList(op.Op.V("tags")); len(t) > 0 {
			r.Folder = asStr(t[0])
		}
		if id := asStr(op.Op.V("operationId")); id != "" {
			r.Description = strings.TrimPrefix(r.Description+"\noperationId: "+id, "\n")
		}
		for _, p := range op.Params {
			name, val, need := asStr(p.V("name")), s.paramValue(p), p.V("required") == true
			kv := model.Pair(name, val)
			switch asStr(p.V("in")) {
			case "query":
				kv.Enabled = model.Bool(need || val != "")
				r.Params = append(r.Params, kv)
			case "header":
				kv.Enabled = model.Bool(need)
				r.Headers = append(r.Headers, kv)
			case "path":
				if !known[name] {
					known[name] = true
					if val == "" {
						kv.Value = "1"
					}
					c.Variables = append(c.Variables, kv)
				}
			case "body":
				r.Body.Mode, r.Body.Raw = "json", ojson.Pretty(s.Sample(p.V("schema")))
			case "formData":
				kv.Type = "text"
				if asStr(p.V("type")) == "file" {
					kv.Type, r.Body.Mode = "file", "formdata"
				} else if r.Body.Mode != "formdata" {
					r.Body.Mode = "urlencoded"
				}
				r.Body.Form = append(r.Body.Form, kv)
			}
		}
		s.requestBody(r, s.Resolve(op.Op.V("requestBody")).V("content"))
		want := "2xx"
		if resp := asObj(op.Op.V("responses")); resp != nil {
			for _, k := range resp.Keys {
				if success.MatchString(k) {
					want = k
					break
				}
			}
		}
		r.Assertions = []model.Assertion{{Type: "status", Op: "eq", Value: model.Text(want), Enabled: model.Bool(true)}}
		c.Requests = append(c.Requests, r)
	}
	return c.Normalize()
}

func (s *Spec) requestBody(r *model.Request, content any) {
	types := asObj(content)
	if types.Len() == 0 {
		return
	}
	if j := JSONContent(content); j != nil {
		ex := j.V("example")
		if ex == nil {
			ex = s.Resolve(firstValue(j.V("examples"))).V("value")
		}
		if ex == nil {
			ex = s.Sample(j.V("schema"))
		}
		r.Body.Mode, r.Body.Raw = "json", ojson.Pretty(ex)
		return
	}
	for ct, mode := range map[string]string{"multipart/form-data": "formdata", "application/x-www-form-urlencoded": "urlencoded"} {
		if !types.Has(ct) || r.Body.Mode == "formdata" {
			continue
		}
		r.Body.Mode, r.Body.Form = mode, nil
		props := asObj(s.Resolve(field(types.V(ct), "schema")).V("properties"))
		if props == nil {
			continue
		}
		for _, k := range props.Keys {
			kv := model.Pair(k, "")
			if kv.Type = "text"; asStr(s.Resolve(props.V(k)).V("format")) == "binary" {
				kv.Type = "file"
			} else {
				kv.Value = model.Text(asStr(s.Sample(props.V(k))))
			}
			r.Body.Form = append(r.Body.Form, kv)
		}
	}
	if r.Body.Mode == "" {
		r.Body.Mode = "text"
		if strings.Contains(types.Keys[0], "xml") {
			r.Body.Mode = "xml"
		}
	}
}

/* ---------------------------------------------------------------- export */

func schemaOf(v any) obj {
	switch x := v.(type) {
	case nil:
		return ojson.Of("nullable", true)
	case []any:
		items := ojson.New()
		if len(x) > 0 {
			items = schemaOf(x[0])
		}
		return ojson.Of("type", "array", "items", items)
	case obj:
		props := ojson.New()
		for _, k := range x.Keys {
			props.Set(k, schemaOf(x.V(k)))
		}
		return ojson.Of("type", "object", "properties", props)
	case json.Number:
		if _, err := x.Int64(); err == nil {
			return ojson.Of("type", "integer")
		}
		return ojson.Of("type", "number")
	case bool:
		return ojson.Of("type", "boolean")
	}
	return ojson.Of("type", "string")
}

var (
	leadVar    = regexp.MustCompile(`^\{\{\s*([\w.-]+)\s*\}\}`)
	origin     = regexp.MustCompile(`(?i)^https?://[^/{}]+`)
	anyOrigin  = regexp.MustCompile(`(?i)^https?://[^/]+`)
	varToken   = regexp.MustCompile(`\{\{\s*([^{}]+?)\s*\}\}`)
	colonParam = regexp.MustCompile(`/:([\w-]+)`)
	ownHeader  = regexp.MustCompile(`(?i)^(content-type|authorization|accept|user-agent|content-length)$`)
)

func operationID(name string) string {
	var sb strings.Builder
	up := false
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' {
			up = sb.Len() > 0
			continue
		}
		if up {
			r = unicode.ToUpper(r)
		} else if sb.Len() == 0 {
			r = unicode.ToLower(r)
		}
		sb.WriteRune(r)
		up = false
	}
	return sb.String()
}

// ToOpenAPI describes a collection as an OpenAPI 3.0.3 document.
func ToOpenAPI(c *model.Collection) any {
	vars := model.Vars(c.Variables)
	lead, server := "", ""
	for _, r := range c.Requests {
		if m := leadVar.FindStringSubmatch(r.URL); m != nil && lead == "" {
			lead = m[1]
		}
		if m := origin.FindString(r.URL); m != "" && server == "" {
			server = m
		}
	}
	srv := ojson.New()
	switch {
	case lead != "" && vars[lead] != "":
		srv.Set("url", vars[lead])
	case lead != "":
		srv.Set("url", "{"+lead+"}").Set("variables", ojson.Of(lead, ojson.Of("default", "http://localhost")))
	case server != "":
		srv.Set("url", server)
	default:
		srv.Set("url", "/")
	}
	info := ojson.Of("title", c.Name, "version", "1.0.0")
	if c.Description != "" {
		info.Set("description", c.Description)
	}
	schemes := ojson.New()
	security := func(a model.Auth) []any {
		name, def := "", obj(nil)
		switch a.Type() {
		case "bearer", "oauth2", "jwt":
			name, def = "bearerAuth", ojson.Of("type", "http", "scheme", "bearer")
		case "basic":
			name, def = "basicAuth", ojson.Of("type", "http", "scheme", "basic")
		case "apikey":
			in, key := "header", a.S("key")
			if a.S("in") == "query" {
				in = "query"
			}
			if key == "" {
				key = "X-API-Key"
			}
			name, def = "apiKeyAuth", ojson.Of("type", "apiKey", "in", in, "name", key)
		default:
			return []any{}
		}
		schemes.Set(name, def)
		return []any{ojson.Of(name, []any{})}
	}
	doc := ojson.Of("openapi", "3.0.3", "info", info, "servers", []any{srv})
	if sec := security(c.Auth); len(sec) > 0 {
		doc.Set("security", sec)
	}
	paths, tags, ids := ojson.New(), []any{}, map[string]bool{}
	seenTag := map[string]bool{}
	for _, r := range c.Requests {
		if !r.IsHTTP() {
			continue
		}
		var names []string
		named := func(re *regexp.Regexp, s, pre string) string {
			return re.ReplaceAllStringFunc(s, func(m string) string {
				n := re.FindStringSubmatch(m)[1]
				names = append(names, n)
				return pre + "{" + n + "}"
			})
		}
		path, _, _ := strings.Cut(anyOrigin.ReplaceAllString(leadVar.ReplaceAllString(r.URL, ""), ""), "?")
		path = named(colonParam, named(varToken, path, ""), "/")
		if !strings.HasPrefix(path, "/") {
			path = "/" + path
		}
		item := asObj(paths.V(path))
		if item == nil {
			item = ojson.New()
			paths.Set(path, item)
		}
		method := strings.ToLower(r.Method)
		if item.Has(method) {
			continue // one operation per path and method
		}
		id := operationID(r.Name)
		if id == "" || ids[id] {
			id = operationID(id + " " + method + " " + path)
		}
		ids[id] = true
		op := ojson.Of("summary", r.Name, "operationId", id)
		if r.Description != "" {
			op.Set("description", r.Description)
		}
		if r.Folder != "" {
			op.Set("tags", []any{r.Folder})
			if !seenTag[r.Folder] {
				seenTag[r.Folder] = true
				tags = append(tags, ojson.Of("name", r.Folder))
			}
		}
		params := []any{}
		param := func(name, in string, need bool, example string) {
			p := ojson.Of("name", name, "in", in, "required", need, "schema", ojson.Of("type", "string"))
			if example != "" && !strings.Contains(example, "{{") {
				p.Set("example", example)
			}
			params = append(params, p)
		}
		for _, n := range names {
			param(n, "path", true, vars[n])
		}
		for _, p := range r.Params {
			if p.Key != "" {
				param(p.Key, "query", p.On(), string(p.Value))
			}
		}
		for _, h := range r.Headers {
			if h.Key != "" && !ownHeader.MatchString(h.Key) {
				param(h.Key, "header", h.On(), "")
			}
		}
		if len(params) > 0 {
			op.Set("parameters", params)
		}
		if b := exportBody(r.Body); b != nil {
			op.Set("requestBody", ojson.Of("content", b))
		}
		status := "200"
		for _, a := range r.Assertions {
			if a.Type == "status" && threeDigits.MatchString(string(a.Value)) {
				status = string(a.Value)
				break
			}
		}
		op.Set("responses", ojson.Of(status, ojson.Of("description", "Successful response")))
		if r.Auth.Type() != "inherit" {
			op.Set("security", security(r.Auth))
		}
		item.Set(method, op)
	}
	doc.Set("paths", paths)
	if len(tags) > 0 {
		doc.Set("tags", tags)
	}
	if schemes.Len() > 0 {
		doc.Set("components", ojson.Of("securitySchemes", schemes))
	}
	return doc
}

func exportBody(b model.Body) obj {
	switch b.Mode {
	case "json":
		// variables stand for any value; quoted ones are strings already
		v, err := ojson.Parse([]byte(varToken.ReplaceAllString(b.Raw, "0")))
		if err != nil {
			return ojson.Of("application/json", ojson.Of("schema", ojson.Of("type", "object")))
		}
		return ojson.Of("application/json", ojson.Of("schema", schemaOf(v), "example", v))
	case "graphql":
		v := ojson.Of("query", b.GraphQL.Query, "variables", ojson.New())
		return ojson.Of("application/json", ojson.Of("schema", schemaOf(v), "example", v))
	case "urlencoded", "formdata":
		ct, props := "application/x-www-form-urlencoded", ojson.New()
		if b.Mode == "formdata" {
			ct = "multipart/form-data"
		}
		for _, f := range b.Form {
			if f.Key == "" {
				continue
			}
			s := ojson.Of("type", "string")
			if f.Type == "file" {
				s.Set("format", "binary")
			}
			props.Set(f.Key, s)
		}
		return ojson.Of(ct, ojson.Of("schema", ojson.Of("type", "object", "properties", props)))
	case "xml", "text":
		c := ojson.Of("schema", ojson.Of("type", "string"))
		if b.Raw != "" {
			c.Set("example", b.Raw)
		}
		return ojson.Of(map[string]string{"xml": "application/xml", "text": "text/plain"}[b.Mode], c)
	}
	return nil
}

// Reply is the example, or a generated sample, of the best described success reply. Status 0 means nothing is described.
func (s *Spec) Reply(op Operation) (body, contentType string, status int) {
	all := asObj(op.Op.V("responses"))
	if all == nil || len(all.Keys) == 0 {
		return "", "", 0
	}
	code := all.Keys[0]
	for _, k := range all.Keys {
		if success.MatchString(k) {
			code = k
			break
		} else if k == "default" {
			code = k
		}
	}
	if status, _ = strconv.Atoi(code); status == 0 {
		status = 200
	}
	r := s.Resolve(all.V(code))
	if r == nil {
		return "", "", status
	}
	text := func(v any, kind string) string {
		if t, isText := v.(string); isText && !strings.Contains(kind, "json") {
			return t
		}
		return ojson.Pretty(v)
	}
	if ex := asObj(r.V("examples")); ex != nil && ex.Has("application/json") { // Swagger 2
		return text(ex.V("application/json"), "json"), "application/json", status
	}
	if r.Has("schema") {
		return text(s.Sample(r.V("schema")), "json"), "application/json", status
	}
	content := asObj(r.V("content"))
	if content == nil || len(content.Keys) == 0 {
		return "", "", status
	}
	contentType = content.Keys[0]
	for _, k := range content.Keys {
		if strings.Contains(k, "json") {
			contentType = k
			break
		}
	}
	c := asObj(content.V(contentType))
	switch {
	case c == nil:
		return "", contentType, status
	case c.Has("example"):
		return text(c.V("example"), contentType), contentType, status
	case asObj(c.V("examples")) != nil && len(asObj(c.V("examples")).Keys) > 0:
		l := asObj(c.V("examples"))
		if x := s.Resolve(l.V(l.Keys[0])); x != nil && x.Has("value") {
			return text(x.V("value"), contentType), contentType, status
		}
	}
	if !c.Has("schema") {
		return "", contentType, status
	}
	return text(s.Sample(c.V("schema")), contentType), contentType, status
}

// RequestSchema is the schema of the JSON body with all references replaced, or nil.
func (s *Spec) RequestSchema(op Operation) any {
	for _, p := range op.Params {
		if asStr(p.V("in")) == "body" {
			return s.inline(p.V("schema"), 0)
		}
	}
	if b := s.Resolve(op.Op.V("requestBody")); b != nil {
		if c := JSONContent(b.V("content")); c != nil && c.V("schema") != nil {
			return s.inline(c.V("schema"), 0)
		}
	}
	return nil
}

func (s *Spec) inline(v any, depth int) any {
	if depth > 12 {
		return true // everything is allowed below this
	}
	switch x := v.(type) {
	case []any:
		out := make([]any, len(x))
		for i, y := range x {
			out[i] = s.inline(y, depth+1)
		}
		return out
	case obj:
		if x.Has("$ref") {
			r := s.Resolve(x)
			if r == nil || r.Has("$ref") {
				return true
			}
			return s.inline(r, depth+1)
		}
		out := ojson.New()
		for _, k := range x.Keys {
			out.Set(k, s.inline(x.V(k), depth+1))
		}
		return out
	}
	return v
}
