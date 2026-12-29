package convert

import (
	"cmp"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/tmpl"
)

var dynCall = regexp.MustCompile(`(?s)^\$([A-Za-z_]\w*)\s*(?:\((.*)\))?$`)

// jsTemplate writes a text with {{variables}} as a JavaScript template literal.
func jsTemplate(s string) string {
	esc := strings.NewReplacer(`\`, `\\`, "`", "\\`", "${", "\\${").Replace
	var out, code strings.Builder
	// cut the text at each variable: Replace returns what lies between, marked with NUL
	var exprs []string
	rest := tmpl.Replace(strings.ReplaceAll(s, "\x00", ""), func(e string) (string, bool) {
		code.Reset()
		if m := dynCall.FindStringSubmatch(e); m != nil {
			code.WriteString("dyn(" + js(m[1]))
			if strings.TrimSpace(m[2]) != "" {
				for _, a := range strings.Split(m[2], ",") {
					code.WriteString(", " + js(strings.Trim(strings.TrimSpace(a), `'"`)))
				}
			}
			code.WriteString(")")
		} else {
			code.WriteString("v[" + js(e) + "] ?? ''")
		}
		exprs = append(exprs, code.String())
		return "\x00", true
	})
	out.WriteByte('`')
	for i, part := range strings.Split(rest, "\x00") {
		if i > 0 {
			out.WriteString("${" + exprs[i-1] + "}")
		}
		out.WriteString(esc(part))
	}
	return out.String() + "`"
}

func seconds(f float64) string { return ojson.Float(max(f, 1)) + "s" }

func k6Scenario(c model.RunConfig) obj {
	n := func(f float64) any { return ojson.From(f) }
	pool := max(1, c.MaxInFlight)
	if c.Mode != "vus" {
		var stages []any
		if c.UseStages {
			for _, s := range c.Stages {
				stages = append(stages, ojson.Of("duration", seconds(s.DurationSec), "target", n(math.Round(s.TPS))))
			}
		} else if c.RampUpSec > 0 {
			stages = []any{ojson.Of("duration", seconds(c.RampUpSec), "target", n(c.TPS)), ojson.Of("duration", seconds(c.DurationSec), "target", n(c.TPS))}
		}
		if stages != nil {
			return ojson.Of("executor", "ramping-arrival-rate", "startRate", n(c.StartTPS), "timeUnit", "1s", "preAllocatedVUs", min(pool, 50), "maxVUs", pool, "stages", stages)
		}
		return ojson.Of("executor", "constant-arrival-rate", "rate", n(max(c.TPS, 1)), "timeUnit", "1s", "duration", seconds(c.DurationSec), "preAllocatedVUs", min(pool, 50), "maxVUs", pool)
	}
	vus := max(1, c.VUs)
	switch {
	case c.Iterations > 0:
		return ojson.Of("executor", "shared-iterations", "vus", vus, "iterations", c.Iterations, "maxDuration", seconds(max(60, c.DurationSec)))
	case c.RampUpSec > 0:
		return ojson.Of("executor", "ramping-vus", "startVUs", 0, "stages", []any{ojson.Of("duration", seconds(c.RampUpSec), "target", vus), ojson.Of("duration", seconds(c.DurationSec), "target", vus)})
	}
	return ojson.Of("executor", "constant-vus", "vus", vus, "duration", seconds(c.DurationSec))
}

func k6Thresholds(c model.RunConfig) obj {
	out := ojson.New()
	add := func(k, v string) { out.Set(k, append(asList(out.V(k)), v)) }
	for _, t := range c.Thresholds {
		op, v := t.Op, ojson.Float(t.Value)
		if op == "" {
			op = "<"
		}
		pct := strconv.FormatFloat(t.Value/100, 'f', -1, 64)
		switch m := t.Metric; {
		case strings.HasPrefix(m, "p") && len(m) > 1 && m[1] >= '0' && m[1] <= '9':
			add("http_req_duration", "p("+m[1:]+")"+op+v)
		case m == "avg" || m == "max":
			add("http_req_duration", m+op+v)
		case m == "errorRate":
			add("http_req_failed", "rate"+op+pct)
		case m == "checkRate":
			add("checks", "rate"+op+pct)
		case m == "rps":
			add("http_reqs", "rate"+op+v)
		}
	}
	return out
}

func gjson(p string) string {
	parts := []string{}
	for _, s := range ojson.ParsePath(p) {
		parts = append(parts, strings.ReplaceAll(fmt.Sprint(s), ".", `\.`))
	}
	return js(strings.Join(parts, "."))
}

func canonical(h string) string {
	parts := strings.Split(strings.ToLower(h), "-")
	for i, p := range parts {
		if p != "" {
			parts[i] = strings.ToUpper(p[:1]) + p[1:]
		}
	}
	return js(strings.Join(parts, "-"))
}

func k6Check(a model.Assertion) (name, fn string) {
	v := string(a.Value)
	val := func(s string) string {
		if strings.Contains(s, "{{") {
			return jsTemplate(s)
		}
		return js(s)
	}
	ops := map[string]string{"lt": "<", "lte": "<=", "gt": ">", "gte": ">=", "eq": "===", "neq": "!=="}
	safe := func(expr string) string { return "(r) => { try { return " + expr + "; } catch (e) { return false; } }" }
	switch a.Type {
	case "status":
		if strings.Contains(v, "{{") {
			op := map[string]string{"lt": "<", "lte": "<=", "gt": ">", "gte": ">=", "neq": "!="}[a.Op]
			return "status " + v, "(r) => r.status " + cmp.Or(op, "==") + " Number(" + val(v) + ")"
		}
		pat := strings.NewReplacer("x", `\d`, "X", `\d`, " ", "", ",", "|").Replace(regexp.QuoteMeta(v))
		neg := ""
		if a.Op == "neq" {
			neg = "!"
		}
		if op := ops[a.Op]; op == "<" || op == "<=" || op == ">" || op == ">=" {
			return "status " + op + " " + v, "(r) => r.status " + op + " Number(" + val(v) + ")"
		}
		return strings.TrimSpace("status " + a.Op + " " + v), "(r) => " + neg + "/^(" + pat + ")$/.test(String(r.status))"
	case "responseTime":
		op := ops[a.Op]
		if op == "" {
			op = "<"
		}
		return "response time " + op + " " + v + "ms", "(r) => r.timings.duration " + op + " Number(" + val(v) + ")"
	case "bodyContains":
		return "body contains " + v, "(r) => String(r.body).includes(" + val(v) + ")"
	case "header":
		h := "r.headers[" + canonical(a.Path) + "]"
		if a.Op == "eq" {
			return "header " + a.Path, "(r) => " + h + " === " + val(v)
		}
		return "header " + a.Path, "(r) => " + h + " !== undefined"
	case "jsonPath":
		got := "r.json(" + gjson(a.Path) + ")"
		switch a.Op {
		case "exists":
			return a.Path + " exists", safe(got + " !== undefined")
		case "notExists":
			return a.Path + " does not exist", safe(got + " === undefined")
		case "contains":
			return a.Path + " contains " + v, safe("String(" + got + ").includes(" + val(v) + ")")
		case "matches":
			return a.Path + " matches " + v, safe("new RegExp(" + val(v) + ").test(String(" + got + "))")
		case "lt", "lte", "gt", "gte":
			return a.Path + " " + ops[a.Op] + " " + v, safe("Number(" + got + ") " + ops[a.Op] + " Number(" + val(v) + ")")
		case "neq":
			return a.Path + " != " + v, safe("String(" + got + ") !== " + val(v))
		}
		return a.Path + " == " + v, safe("String(" + got + ") === " + val(v))
	}
	return "", ""
}

func k6Request(i int, r *model.Request, col *model.Collection) string {
	auth := r.Auth
	if auth.Type() == "inherit" {
		auth = model.Auth{"type": "none"}
		if col != nil && col.Auth != nil {
			auth = col.Auth
		}
	}
	var b strings.Builder
	line := func(s ...string) { b.WriteString("    " + strings.Join(s, "") + "\n") }
	fmt.Fprintf(&b, "  // %d. %s\n  {\n", i+1, strings.NewReplacer("\n", " ", "\r", " ").Replace(r.Name))
	link := jsTemplate(r.URL)
	var qs []string
	query := func(k, v string) { qs = append(qs, url.QueryEscape(k)+"=${encodeURIComponent("+jsTemplate(v)+")}") }
	for _, p := range model.Enabled(r.Params) {
		query(p.Key, string(p.Value))
	}
	if auth.Type() == "apikey" && auth.S("in") == "query" {
		query(auth.S("key"), auth.S("value"))
	}
	if len(qs) > 0 {
		sep := "?"
		if strings.Contains(r.URL, "?") {
			sep = "&"
		}
		link = link[:len(link)-1] + sep + strings.Join(qs, "&") + "`"
	}
	line("const headers = {")
	typed := false
	for _, h := range model.Enabled(r.Headers) {
		line("  ", js(h.Key), ": ", jsTemplate(string(h.Value)), ",")
		typed = typed || strings.EqualFold(h.Key, "content-type")
	}
	switch auth.Type() {
	case "bearer":
		prefix := auth.S("prefix")
		if prefix == "" {
			prefix = "Bearer"
		}
		line("  Authorization: ", jsTemplate(prefix+" "+auth.S("token")), ",")
	case "basic":
		line("  Authorization: 'Basic ' + encoding.b64encode(", jsTemplate(auth.S("username")+":"+auth.S("password")), "),")
	case "apikey":
		if auth.S("in") != "query" && auth.S("key") != "" {
			line("  ", js(auth.S("key")), ": ", jsTemplate(auth.S("value")), ",")
		}
	case "oauth2", "jwt", "hmac", "awsv4":
		line("  // TODO: ", auth.Type(), " authentication is not exported")
	}
	ct, body := "", "null"
	switch r.Body.Mode {
	case "json", "xml", "text":
		body, ct = jsTemplate(r.Body.Raw), map[string]string{"json": "application/json", "xml": "application/xml", "text": "text/plain"}[r.Body.Mode]
	case "urlencoded", "formdata":
		var fs []string
		for _, f := range model.Enabled(r.Body.Form) {
			v := jsTemplate(string(f.Value))
			if f.Type == "file" {
				v = fmt.Sprintf("http.file(FILES[%s], %s)", js(fileName(f)), js(fileName(f)))
			}
			fs = append(fs, js(f.Key)+": "+v)
		}
		body = "{ " + strings.Join(fs, ", ") + " }"
	case "graphql":
		vars := string(r.Body.GraphQL.Variables)
		if strings.TrimSpace(vars) == "" {
			vars = "{}"
		}
		body, ct = "JSON.stringify({ query: "+jsTemplate(r.Body.GraphQL.Query)+", variables: JSON.parse("+jsTemplate(vars)+") })", "application/json"
	}
	if ct != "" && !typed {
		line("  'Content-Type': ", js(ct), ",")
	}
	line("};")
	redirects := "10"
	if r.Settings.FollowRedirects != nil && !*r.Settings.FollowRedirects {
		redirects = "0"
	}
	line("const res = http.request(", js(r.Method), ", ", link, ", ", body, ", { headers, tags: { name: ", js(r.Name), " }, timeout: '", strconv.Itoa(max(r.Settings.TimeoutMs, 1)), "ms', redirects: ", redirects, " });")
	var checks []string
	for _, a := range r.Assertions {
		if a.Enabled == nil || *a.Enabled {
			if n, f := k6Check(a); f != "" {
				checks = append(checks, "      "+js(n)+": "+f+",\n")
			}
		}
	}
	if checks != nil {
		line("check(res, {\n", strings.Join(checks, ""), "    });")
	}
	for _, x := range r.Extract {
		if x.Var == "" || x.Enabled != nil && !*x.Enabled {
			continue
		}
		to := "v[" + js(x.Var) + "]"
		switch x.From {
		case "json":
			line("try { const val = res.json(", gjson(x.Path), "); if (val !== undefined) ", to, " = typeof val === 'object' ? JSON.stringify(val) : String(val); } catch (e) { /* not JSON */ }")
		case "header":
			line("if (res.headers[", canonical(x.Path), "] !== undefined) ", to, " = res.headers[", canonical(x.Path), "];")
		case "regex":
			line("{ const m = new RegExp(", js(x.Path), ").exec(String(res.body)); if (m) ", to, " = m[1] ?? m[0]; }")
		case "status":
			line(to, " = String(res.status);")
		}
	}
	return b.String() + "  }\n"
}

// K6 describes what to export.
type K6 struct {
	Name         string
	Requests     []*model.Request
	Collection   *model.Collection
	Environment  *model.Environment
	Globals      []model.KV
	Config       model.RunConfig
	CallbackBase string
}

func ToK6(k K6) string {
	vars := ojson.New()
	lists := [][]model.KV{k.Globals}
	if k.Collection != nil {
		lists = append(lists, k.Collection.Variables)
	}
	if k.Environment != nil {
		lists = append(lists, k.Environment.Variables)
	}
	for _, l := range lists {
		for _, v := range model.Enabled(l) {
			vars.Set(v.Key, string(v.Value))
		}
	}
	insecure := k.Config.Insecure
	files := ojson.New()
	var blocks strings.Builder
	n := 0
	for _, r := range k.Requests {
		if !r.IsHTTP() {
			continue
		}
		insecure = insecure || r.Settings.Insecure
		for _, f := range model.Enabled(r.Body.Form) {
			if r.Body.Mode == "formdata" && f.Type == "file" {
				files.Set(fileName(f), true)
			}
		}
		blocks.WriteString("  REQUEST_ID = '';\n" + k6Request(n, r, k.Collection))
		n++
	}
	opts := ojson.Of("scenarios", ojson.Of("main", k6Scenario(k.Config)), "thresholds", k6Thresholds(k.Config), "insecureSkipTLSVerify", insecure, "noConnectionReuse", k.Config.KeepAlive != nil && !*k.Config.KeepAlive)
	var b strings.Builder
	add := func(s ...string) { b.WriteString(strings.Join(s, "") + "\n") }
	add("// ", strings.ReplaceAll(k.Name, "\n", " "), "\n// Generated by ApiStorm on ", time.Now().UTC().Format(time.RFC3339), "\n// Run with:  k6 run script.js\nimport http from 'k6/http';\nimport { check, sleep } from 'k6';")
	if strings.Contains(blocks.String(), "encoding.b64encode") {
		add("import encoding from 'k6/encoding';")
	}
	row := ""
	if len(k.Config.Data.Rows) > 0 {
		add("import { SharedArray } from 'k6/data';")
		row = ", DATA[(__ITER + (__VU - 1) * 1000) % DATA.length]"
		if k.Config.Data.Mode == "random" {
			row = ", DATA[Math.floor(Math.random() * DATA.length)]"
		}
	}
	add("\nexport const options = ", ojson.Pretty(opts), ";\n\n// Variables (environment + collection + globals, resolved at export time)\nconst VARS = ", ojson.Pretty(vars), ";\nconst CALLBACK_BASE = ", js(k.CallbackBase), ";")
	if row != "" {
		add("const DATA = new SharedArray('data', () => ", ojson.Compact(k.Config.Data.Rows), ");")
	}
	if files.Len() > 0 {
		add("// files must lie next to this script")
		add("const FILES = {")
		for _, f := range files.Keys {
			add("  ", js(f), ": open(", js(f), ", 'b'),")
		}
		add("};")
	}
	add(k6Helpers)
	add("export default function () {\n  const v = Object.assign({}, VARS", row, ");")
	b.WriteString(blocks.String())
	if k.Config.ThinkTimeMs > 0 || k.Config.ThinkJitterMs > 0 {
		add(fmt.Sprintf("  sleep((%d + Math.random() * %d) / 1000);", k.Config.ThinkTimeMs, k.Config.ThinkJitterMs))
	}
	add("}")
	return b.String()
}

const k6Helpers = `
function uuidv4() {
  return 'xxxxxxxx-xxxx-4xxx-yxxx-xxxxxxxxxxxx'.replace(/[xy]/g, (c) => {
    const r = (Math.random() * 16) | 0;
    return (c === 'x' ? r : (r & 0x3) | 0x8).toString(16);
  });
}
const rint = (a, b) => Math.floor(Math.random() * (b - a + 1)) + a;
const rstr = (n, set) => Array.from({ length: n }, () => set[Math.floor(Math.random() * set.length)]).join('');
const one = (list) => list[Math.floor(Math.random() * list.length)];
const LOWER = 'abcdefghijklmnopqrstuvwxyz';
let REQUEST_ID = '';
function dyn(name, ...a) {
  switch (name) {
    case 'requestId': return REQUEST_ID || (REQUEST_ID = uuidv4());
    case 'callbackUrl': return CALLBACK_BASE + '/cb/' + encodeURIComponent(a[0] || 'default') + '/' + dyn('requestId');
    case 'timestamp': return String(Math.floor(Date.now() / 1000));
    case 'timestampMs': return String(Date.now());
    case 'isoTimestamp': return new Date().toISOString();
    case 'date': return new Date().toISOString().slice(0, 10);
    case 'randomInt': return String(a.length >= 2 ? rint(Number(a[0]), Number(a[1])) : rint(0, 1000));
    case 'randomFloat': return (a.length >= 2 ? Number(a[0]) + Math.random() * (Number(a[1]) - Number(a[0])) : Math.random() * 1000).toFixed(Number(a[2] || 2));
    case 'randomString': return rstr(Number(a[0] || 12), LOWER + LOWER.toUpperCase() + '0123456789');
    case 'randomAlpha': return rstr(Number(a[0] || 8), LOWER);
    case 'randomDigits': return rstr(Number(a[0] || 6), '0123456789');
    case 'randomHex': return rstr(Number(a[0] || 16), '0123456789abcdef');
    case 'randomBoolean': return String(Math.random() < 0.5);
    case 'randomFirstName': return one(['James', 'Mary', 'Aarav', 'Priya', 'Liam', 'Emma']);
    case 'randomLastName': return one(['Smith', 'Sharma', 'Garcia', 'Chen', 'Patel']);
    case 'randomFullName': return dyn('randomFirstName') + ' ' + dyn('randomLastName');
    case 'randomEmail': return 'user.' + rstr(8, LOWER + '0123456789') + '@example.com';
    case 'randomPhone': return '+1' + rint(200, 999) + rint(200, 999) + rint(1000, 9999);
    case 'randomCity': return one(['Mumbai', 'Pune', 'London', 'Berlin', 'Tokyo']);
    case 'randomWord': return one(['alpha', 'bravo', 'delta', 'echo', 'nova']);
    case 'randomItem': return a.length ? one(a) : '';
    case 'iteration': return String(__ITER);
    case 'vu': return String(__VU);
    case 'env': return __ENV[a[0]] || '';
    default: return uuidv4();
  }
}
`
