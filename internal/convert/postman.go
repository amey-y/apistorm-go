package convert

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

type obj = *ojson.Object

// Lenient access to documents of unknown shape.
func asObj(v any) obj    { o, _ := v.(obj); return o }
func asList(v any) []any { l, _ := v.([]any); return l }
func asStr(v any) string { return ojson.String(v) }
func field(v any, path ...string) any {
	for _, k := range path {
		v = asObj(v).V(k)
	}
	return v
}

// description fields are text or {content: text}
func text(v any) string {
	if o := asObj(v); o != nil {
		return asStr(o.V("content"))
	}
	return asStr(v)
}

func pmPairs(v any) []model.KV {
	out := []model.KV{}
	for _, x := range asList(v) {
		o := asObj(x)
		k := asStr(o.V("key"))
		if !o.Has("key") {
			k = asStr(o.V("name"))
		}
		p := model.Pair(k, asStr(o.V("value")))
		p.Enabled = model.Bool(o.V("disabled") != true)
		p.Description = text(o.V("description"))
		p.Secret = asStr(o.V("type")) == "secret"
		out = append(out, p)
	}
	return out
}

func pmAuth(v any) model.Auth {
	a := asObj(v)
	if a == nil {
		return nil
	}
	typ := asStr(a.V("type"))
	raw := func(k string) any {
		if l, ok := a.V(typ).([]any); ok {
			for _, x := range l {
				if asStr(field(x, "key")) == k {
					return field(x, "value")
				}
			}
			return nil
		}
		return field(a.V(typ), k)
	}
	get := func(k, def string) string {
		if s := asStr(raw(k)); s != "" {
			return s
		}
		return def
	}
	pick := func(k, is, then, other string) string {
		if get(k, "") == is {
			return then
		}
		return other
	}
	switch typ {
	case "noauth", "":
		return model.Auth{"type": "none"}
	case "bearer":
		return model.Auth{"type": typ, "token": get("token", "")}
	case "basic":
		return model.Auth{"type": typ, "username": get("username", ""), "password": get("password", "")}
	case "apikey":
		return model.Auth{"type": typ, "key": get("key", ""), "value": get("value", ""), "in": pick("in", "query", "query", "header")}
	case "oauth2":
		g := get("grant_type", "client_credentials")
		switch g {
		case "authorization_code_with_pkce":
			g = "authorization_code"
		case "password_credentials":
			g = "password"
		}
		return model.Auth{"type": typ, "grantType": g, "tokenUrl": get("accessTokenUrl", ""), "authUrl": get("authUrl", ""), "clientId": get("clientId", ""), "clientSecret": get("clientSecret", ""),
			"scope": get("scope", ""), "username": get("username", ""), "password": get("password", ""), "clientAuth": pick("client_authentication", "body", "body", "basic"), "redirectUri": get("redirect_uri", "")}
	case "jwt":
		return model.Auth{"type": typ, "algorithm": get("algorithm", "HS256"), "secret": get("secret", ""), "secretBase64": raw("isSecretBase64Encoded") == true, "privateKey": get("privateKey", ""),
			"payload": get("payload", "{}"), "header": get("header", "{}"), "addTo": pick("addTokenTo", "queryParam", "query", "header"), "prefix": get("headerPrefix", "Bearer"), "queryParam": get("queryParamKey", "token")}
	case "awsv4":
		return model.Auth{"type": typ, "accessKey": get("accessKey", ""), "secretKey": get("secretKey", ""), "region": get("region", "us-east-1"), "service": get("service", ""), "sessionToken": get("sessionToken", "")}
	}
	return model.Auth{"type": "none", "unsupported": typ}
}

func pmScripts(events any) (s model.Scripts) {
	for _, e := range asList(events) {
		code := ""
		switch x := field(e, "script", "exec").(type) {
		case []any:
			lines := make([]string, len(x))
			for i, l := range x {
				lines[i] = asStr(l)
			}
			code = strings.Join(lines, "\n")
		default:
			code = asStr(x)
		}
		switch asStr(field(e, "listen")) {
		case "prerequest":
			s.Pre = code
		case "test":
			s.Post = code
		}
	}
	return s
}

func rawPairs(qs string) []model.KV {
	out := []model.KV{}
	for _, p := range strings.Split(qs, "&") {
		if p != "" {
			k, v, _ := strings.Cut(p, "=")
			out = append(out, model.Pair(k, v))
		}
	}
	return out
}

func joined(v any, sep string) string {
	if l, ok := v.([]any); ok {
		parts := make([]string, len(l))
		for i, x := range l {
			if parts[i] = asStr(x); asObj(x) != nil {
				parts[i] = asStr(field(x, "value"))
			}
		}
		return strings.Join(parts, sep)
	}
	return asStr(v)
}

func pmURL(v any) (string, []model.KV) {
	u := asObj(v)
	if u == nil {
		base, qs, _ := strings.Cut(asStr(v), "?")
		return base, rawPairs(qs)
	}
	raw := asStr(u.V("raw"))
	if raw == "" {
		if p := asStr(u.V("protocol")); p != "" {
			raw = p + "://"
		}
		raw += joined(u.V("host"), ".")
		if p := asStr(u.V("port")); p != "" {
			raw += ":" + p
		}
		if p := joined(u.V("path"), "/"); p != "" {
			raw += "/" + p
		}
	}
	base, qs, _ := strings.Cut(raw, "?")
	params := pmPairs(u.V("query"))
	if !u.Has("query") {
		params = rawPairs(qs)
	}
	for _, x := range asList(u.V("variable")) { // /users/:id
		k, val := asStr(field(x, "key")), asStr(field(x, "value"))
		if k == "" {
			continue
		}
		if val == "" {
			val = "{{" + k + "}}"
		}
		segs := strings.Split(base, "/")
		for i := range segs {
			if segs[i] == ":"+k {
				segs[i] = val
			}
		}
		base = strings.Join(segs, "/")
	}
	return base, params
}

func pmBody(v any) model.Body {
	b := asObj(v)
	out := model.Body{Mode: "none"}
	if b == nil || b.V("disabled") == true {
		return out
	}
	switch mode := asStr(b.V("mode")); mode {
	case "raw":
		out.Raw = asStr(b.V("raw"))
		switch lang := asStr(field(b, "options", "raw", "language")); {
		case lang == "json" || lang == "xml":
			out.Mode = lang
		case lang == "" && strings.IndexAny(strings.TrimSpace(out.Raw)+" ", "{[") == 0:
			out.Mode = "json"
		default:
			out.Mode = "text"
		}
	case "urlencoded":
		out.Mode, out.Form = mode, pmPairs(b.V(mode))
	case "formdata":
		out.Mode, out.Form = mode, pmPairs(b.V(mode))
		for i, x := range asList(b.V(mode)) {
			out.Form[i].Type, out.Form[i].Secret = "text", false
			if asStr(field(x, "type")) == "file" {
				src := field(x, "src")
				if l := asList(src); len(l) > 0 {
					src = l[0]
				}
				out.Form[i].Type, out.Form[i].FileName = "file", baseName(asStr(src))
			}
		}
	case "graphql":
		out.Mode = mode
		out.GraphQL = model.GraphQL{Query: asStr(field(b, mode, "query")), Variables: model.Text(asStr(field(b, mode, "variables")))}
	}
	return out
}

func isPostmanCollection(o obj) bool {
	_, items := o.V("item").([]any)
	return items && asObj(o.V("info")) != nil
}

func isPostmanEnvironment(o obj) bool {
	_, vals := o.V("values").([]any)
	return vals && (o.Has("_postman_variable_scope") || o.Has("name"))
}

func fromPostman(o obj) *model.Collection {
	c := &model.Collection{Name: asStr(field(o, "info", "name")), Description: text(field(o, "info", "description")), Variables: pmPairs(o.V("variable")), Auth: pmAuth(o.V("auth")), Scripts: pmScripts(o.V("event"))}
	if c.Name == "" {
		c.Name = "Imported collection"
	}
	// Postman applies auth and scripts of a folder to everything in it; here they move into the requests
	type folder struct {
		path    []string
		auth    model.Auth
		scripts model.Scripts
	}
	join := func(a, b string) string {
		if strings.TrimSpace(a) == "" || strings.TrimSpace(b) == "" {
			return a + b
		}
		return "{\n" + a + "\n}\n{\n" + b + "\n}"
	}
	var walk func(items any, f folder)
	walk = func(items any, f folder) {
		for _, x := range asList(items) {
			it := asObj(x)
			name := asStr(it.V("name"))
			if _, isFolder := it.V("item").([]any); isFolder {
				if name == "" {
					name = "Folder"
				}
				sub := folder{path: append(slices.Clone(f.path), strings.ReplaceAll(name, " / ", "/")), auth: f.auth}
				if a := pmAuth(it.V("auth")); a != nil {
					sub.auth = a
				}
				s := pmScripts(it.V("event"))
				sub.scripts = model.Scripts{Pre: join(f.scripts.Pre, s.Pre), Post: join(f.scripts.Post, s.Post)}
				walk(it.V("item"), sub)
				continue
			}
			src := asObj(it.V("request"))
			if src == nil {
				src = ojson.Of("url", asStr(it.V("request")))
			}
			r := &model.Request{Name: name, Method: asStr(src.V("method")), Headers: pmPairs(src.V("header")), Body: pmBody(src.V("body")), Auth: pmAuth(src.V("auth")), Folder: strings.Join(f.path, " / "), Description: text(src.V("description"))}
			r.URL, r.Params = pmURL(src.V("url"))
			if r.Auth == nil {
				r.Auth = f.auth
			}
			s := pmScripts(it.V("event"))
			r.Scripts = model.Scripts{Pre: join(f.scripts.Pre, s.Pre), Post: join(f.scripts.Post, s.Post)}
			r.Normalize()
			if r.Name == "" {
				r.Name = short(r.Method+" "+r.URL, 80)
			}
			c.Requests = append(c.Requests, r.Clone())
		}
	}
	walk(o.V("item"), folder{})
	return c.Normalize()
}

func envFromPostman(o obj) *model.Environment {
	e := &model.Environment{Name: asStr(o.V("name")), Variables: pmPairs(o.V("values"))}
	for i, x := range asList(o.V("values")) {
		e.Variables[i].Enabled = model.Bool(field(x, "enabled") != false)
	}
	if e.Name == "" {
		e.Name = "Imported environment"
	}
	return e
}

/* ---------------------------------------------------------------- export */

func toPmAuth(a model.Auth) any {
	list := func(kv ...any) []any {
		out := []any{}
		for i := 0; i < len(kv); i += 2 {
			t := "string"
			if _, ok := kv[i+1].(bool); ok {
				t = "boolean"
			}
			out = append(out, ojson.Of("key", kv[i], "value", kv[i+1], "type", t))
		}
		return out
	}
	def := func(k, d string) string {
		if s := a.S(k); s != "" {
			return s
		}
		return d
	}
	pick := func(k, is, then, other string) string {
		if a.S(k) == is {
			return then
		}
		return other
	}
	var vals []any
	switch a.Type() {
	case "none":
		return ojson.Of("type", "noauth")
	case "bearer":
		vals = list("token", a.S("token"))
	case "basic":
		vals = list("username", a.S("username"), "password", a.S("password"))
	case "apikey":
		vals = list("key", a.S("key"), "value", a.S("value"), "in", def("in", "header"))
	case "oauth2":
		vals = list("grant_type", pick("grantType", "password", "password_credentials", def("grantType", "client_credentials")), "accessTokenUrl", a.S("tokenUrl"), "authUrl", a.S("authUrl"), "clientId", a.S("clientId"),
			"clientSecret", a.S("clientSecret"), "scope", a.S("scope"), "username", a.S("username"), "password", a.S("password"), "client_authentication", pick("clientAuth", "body", "body", "header"), "addTokenTo", "header")
	case "jwt":
		vals = list("algorithm", def("algorithm", "HS256"), "secret", a.S("secret"), "isSecretBase64Encoded", a.Bool("secretBase64", false), "privateKey", a.S("privateKey"), "payload", def("payload", "{}"), "header", def("header", "{}"),
			"addTokenTo", pick("addTo", "query", "queryParam", "header"), "headerPrefix", a.Or("prefix", "Bearer"), "queryParamKey", def("queryParam", "token"))
	case "awsv4":
		vals = list("accessKey", a.S("accessKey"), "secretKey", a.S("secretKey"), "region", a.S("region"), "service", a.S("service"), "sessionToken", a.S("sessionToken"))
	default:
		return nil
	}
	return ojson.Of("type", a.Type(), a.Type(), vals)
}

var (
	threeDigits = regexp.MustCompile(`^\d{3}$`)
	identifier  = regexp.MustCompile(`^[A-Za-z_$][\w$]*$`)
)

func jsPath(p string) string {
	out := "pm.response.json()"
	for _, s := range ojson.ParsePath(p) {
		switch x := s.(type) {
		case int:
			out += "[" + strconv.Itoa(x) + "]"
		case string:
			if identifier.MatchString(x) {
				out += "." + x
			} else {
				out += "[" + js(x) + "]"
			}
		}
	}
	return out
}

func js(s string) string { return ojson.Compact(s) }

// rulesToScript writes checks and extraction rules as Postman tests.
func rulesToScript(r *model.Request) []string {
	var out []string
	add := func(name, body string) { out = append(out, "pm.test("+js(name)+", () => "+body+");") }
	want := func(v string) string {
		if strings.Contains(v, "{{") {
			return "pm.variables.replaceIn(" + js(v) + ")"
		}
		return js(v)
	}
	for _, a := range r.Assertions {
		if a.Enabled != nil && !*a.Enabled {
			continue
		}
		v := string(a.Value)
		switch a.Type {
		case "status":
			if threeDigits.MatchString(v) && (a.Op == "" || a.Op == "eq") {
				add("Status is "+v, "pm.response.to.have.status("+v+")")
			} else if a.Op == "" || a.Op == "eq" || a.Op == "in" {
				alt := strings.Split(strings.NewReplacer("x", `\d`, "X", `\d`, " ", "").Replace(v), ",")
				add("Status "+v, "pm.expect(String(pm.response.code)).to.match(/^("+strings.Join(alt, "|")+")$/)")
			}
		case "responseTime":
			if n, err := strconv.ParseFloat(v, 64); err == nil {
				add("Response time < "+v+"ms", "pm.expect(pm.response.responseTime).to.be.below("+ojson.Float(n)+")")
			}
		case "bodyContains":
			add("Body contains", "pm.expect(pm.response.text()).to.include("+want(v)+")")
		case "header":
			add("Header "+a.Path, "pm.response.to.have.header("+js(a.Path)+")")
		case "jsonPath":
			switch a.Op {
			case "exists":
				add(a.Path+" exists", "pm.expect("+jsPath(a.Path)+").to.exist")
			case "", "eq":
				add(a.Path+" equals", "pm.expect(String("+jsPath(a.Path)+")).to.eql("+want(v)+")")
			}
		}
	}
	for _, x := range r.Extract {
		if x.Var == "" || x.Enabled != nil && !*x.Enabled {
			continue
		}
		switch x.From {
		case "json":
			out = append(out, "pm.environment.set("+js(x.Var)+", "+jsPath(x.Path)+");")
		case "header":
			out = append(out, "pm.environment.set("+js(x.Var)+", pm.response.headers.get("+js(x.Path)+"));")
		}
	}
	return out
}

func pmEvents(pre string, post []string) []any {
	out := []any{}
	ev := func(listen string, lines []string) {
		exec := make([]any, len(lines))
		for i, l := range lines {
			exec[i] = l
		}
		out = append(out, ojson.Of("listen", listen, "script", ojson.Of("type", "text/javascript", "exec", exec)))
	}
	if strings.TrimSpace(pre) != "" {
		ev("prerequest", strings.Split(pre, "\n"))
	}
	if len(post) > 0 {
		ev("test", post)
	}
	return out
}

func lines(s string) []string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return strings.Split(s, "\n")
}

func toPmPairs(list []model.KV) []any {
	out := []any{}
	for _, x := range list {
		o := ojson.Of("key", x.Key, "value", string(x.Value))
		if x.Type == "file" {
			o = ojson.Of("key", x.Key, "type", "file", "src", x.FileName)
		}
		if x.Enabled != nil && !*x.Enabled {
			o.Set("disabled", true)
		}
		if x.Description != "" {
			o.Set("description", x.Description)
		}
		out = append(out, o)
	}
	return out
}

func toPmBody(b model.Body) any {
	switch b.Mode {
	case "json", "xml", "text":
		return ojson.Of("mode", "raw", "raw", b.Raw, "options", ojson.Of("raw", ojson.Of("language", b.Mode)))
	case "urlencoded", "formdata":
		return ojson.Of("mode", b.Mode, b.Mode, toPmPairs(b.Form))
	case "graphql":
		return ojson.Of("mode", b.Mode, b.Mode, ojson.Of("query", b.GraphQL.Query, "variables", string(b.GraphQL.Variables)))
	}
	return nil
}

var urlParts = regexp.MustCompile(`^(?:(https?)://)?([^/]+)(/.*)?$`)

func toPmItem(r *model.Request) obj {
	raw := r.URL
	var qs []string
	for _, p := range model.Enabled(r.Params) {
		qs = append(qs, p.Key+"="+string(p.Value))
	}
	if len(qs) > 0 {
		raw += "?" + strings.Join(qs, "&")
	}
	u := ojson.Of("raw", raw)
	if m := urlParts.FindStringSubmatch(r.URL); m != nil {
		split := func(s, sep string) (out []any) {
			for _, p := range strings.Split(s, sep) {
				out = append(out, p)
			}
			return out
		}
		if m[1] != "" {
			u.Set("protocol", m[1])
		}
		if strings.HasPrefix(m[2], "{{") {
			u.Set("host", []any{m[2]})
		} else {
			u.Set("host", split(m[2], "."))
		}
		if m[3] != "" {
			u.Set("path", split(m[3][1:], "/"))
		}
	}
	if len(r.Params) > 0 {
		u.Set("query", toPmPairs(r.Params))
	}
	req := ojson.Of("method", r.Method, "header", toPmPairs(r.Headers), "url", u)
	if r.Description != "" {
		req.Set("description", r.Description)
	}
	if b := toPmBody(r.Body); b != nil {
		req.Set("body", b)
	}
	if a := toPmAuth(r.Auth); a != nil {
		req.Set("auth", a)
	}
	item := ojson.Of("name", r.Name, "request", req, "response", []any{})
	if ev := pmEvents(r.Scripts.Pre, append(lines(r.Scripts.Post), rulesToScript(r)...)); len(ev) > 0 {
		item.Set("event", ev)
	}
	return item
}

// ToPostman writes a Postman v2.1 collection.
func ToPostman(c *model.Collection) any {
	root := ojson.Of("item", []any{})
	folders := map[string]obj{"": root}
	add := func(to obj, x any) { to.Set("item", append(asList(to.V("item")), x)) }
	var folder func(path string) obj
	folder = func(path string) obj {
		if f := folders[path]; f != nil {
			return f
		}
		parent, name := "", path
		if i := strings.LastIndex(path, " / "); i >= 0 {
			parent, name = path[:i], path[i+3:]
		}
		f := ojson.Of("name", name, "item", []any{})
		add(folder(parent), f)
		folders[path] = f
		return f
	}
	for _, r := range c.Requests {
		if r.IsHTTP() {
			add(folder(r.Folder), toPmItem(r))
		}
	}
	out := ojson.Of("info", ojson.Of("_postman_id", c.ID, "name", c.Name, "description", c.Description, "schema", "https://schema.getpostman.com/json/collection/v2.1.0/collection.json"),
		"item", root.V("item"), "variable", toPmPairs(c.Variables))
	if c.Auth.Type() != "none" {
		if a := toPmAuth(c.Auth); a != nil {
			out.Set("auth", a)
		}
	}
	if ev := pmEvents(c.Scripts.Pre, lines(c.Scripts.Post)); len(ev) > 0 {
		out.Set("event", ev)
	}
	return out
}

func EnvironmentToPostman(e *model.Environment) any {
	vals := []any{}
	for _, v := range e.Variables {
		t := "default"
		if v.Secret {
			t = "secret"
		}
		vals = append(vals, ojson.Of("key", v.Key, "value", string(v.Value), "type", t, "enabled", v.Enabled == nil || *v.Enabled))
	}
	return ojson.Of("id", e.ID, "name", e.Name, "_postman_variable_scope", "environment", "_postman_exported_using", "ApiStorm", "values", vals)
}
