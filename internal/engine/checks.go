package engine

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dlclark/regexp2"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

// Check is the result of one assertion or script test.
type Check struct {
	Name     string `json:"name"`
	Pass     bool   `json:"pass"`
	Actual   any    `json:"actual,omitempty"`
	Expected string `json:"expected,omitempty"` // when it contains variables
	Error    string `json:"error,omitempty"`
	Source   string `json:"source,omitempty"` // script
	Skipped  bool   `json:"skipped,omitempty"`
}

func on(b *bool) bool { return b == nil || *b }

// NeedsBody reports whether checks or extraction rules read the response body.
func NeedsBody(r *model.Request) bool {
	for _, a := range r.Assertions {
		if on(a.Enabled) && (a.Type == "bodyContains" || a.Type == "jsonPath") {
			return true
		}
	}
	for _, x := range r.Extract {
		if on(x.Enabled) && (x.From == "json" || x.From == "regex") {
			return true
		}
	}
	return false
}

var regexes sync.Map

// matcher returns the groups of the first match, or nil.
type matcher func(string) []string

// compile caches expressions, because checks run on every request of a load test.
// JavaScript features that Go's engine lacks, such as lookaheads, use a slower engine with a time limit.
func compile(s string) matcher {
	if v, ok := regexes.Load(s); ok {
		return v.(matcher)
	}
	var m matcher
	if re, err := regexp.Compile(s); err == nil {
		m = func(t string) []string {
			i := re.FindStringSubmatchIndex(t)
			if i == nil {
				return nil
			}
			out := []string{t[i[0]:i[1]]}
			for g := 2; g+1 < len(i) && i[g] >= 0; g += 2 {
				out = append(out, t[i[g]:i[g+1]])
			}
			return out
		}
	} else if re, err := regexp2.Compile(s, regexp2.ECMAScript); err == nil {
		re.MatchTimeout = time.Second
		m = func(t string) []string {
			x, err := re.FindStringMatch(t)
			if err != nil || x == nil {
				return nil
			}
			out := []string{x.String()}
			for _, g := range x.Groups()[1:] {
				if len(g.Captures) == 0 {
					break
				}
				out = append(out, g.String())
			}
			return out
		}
	}
	regexes.Store(s, m)
	return m
}

// lazyJSON parses a body at most once.
type lazyJSON struct {
	body   []byte
	parsed bool
	ok     bool
	v      any
}

func (l *lazyJSON) get() (any, bool) {
	if !l.parsed {
		l.parsed = true
		v, err := ojson.Parse(l.body)
		l.v, l.ok = v, err == nil
	}
	return l.v, l.ok
}

func compare(actual any, exists bool, op, want string) bool {
	got := ojson.String(actual)
	number := func(f func(a, b float64) bool) bool {
		a, e1 := strconv.ParseFloat(strings.TrimSpace(got), 64)
		b, e2 := strconv.ParseFloat(strings.TrimSpace(want), 64)
		return e1 == nil && e2 == nil && f(a, b)
	}
	switch op {
	case "exists":
		return exists && actual != nil
	case "notExists":
		return !exists || actual == nil
	case "eq":
		return got == want
	case "neq":
		return got != want
	case "lt":
		return number(func(a, b float64) bool { return a < b })
	case "lte":
		return number(func(a, b float64) bool { return a <= b })
	case "gt":
		return number(func(a, b float64) bool { return a > b })
	case "gte":
		return number(func(a, b float64) bool { return a >= b })
	case "contains":
		return strings.Contains(got, want)
	case "notContains":
		return !strings.Contains(got, want)
	case "in":
		return slices.ContainsFunc(strings.Split(want, ","), func(s string) bool { return strings.TrimSpace(s) == got })
	case "matches":
		m := compile(want)
		return m != nil && m(got) != nil
	}
	return false
}

// statusMatches understands 200, 2xx and lists such as 2xx,404.
func statusMatches(status int, op, want string) bool {
	if op != "" && op != "eq" && op != "in" && op != "neq" {
		return compare(int64(status), true, op, want)
	}
	s := strconv.Itoa(status)
	hit := slices.ContainsFunc(strings.Split(want, ","), func(p string) bool {
		p = strings.ToLower(strings.TrimSpace(p))
		if len(p) != 3 || len(s) != 3 {
			return p == s
		}
		for i := range 3 {
			if p[i] != 'x' && p[i] != s[i] {
				return false
			}
		}
		return true
	})
	return hit != (op == "neq")
}

func label(a model.Assertion) string {
	v := string(a.Value)
	val := " " + v
	if a.Op == "exists" || a.Op == "notExists" {
		val = ""
	}
	switch a.Type {
	case "status":
		return "Status " + or(a.Op, "eq") + " " + v
	case "responseTime":
		return "Response time " + or(a.Op, "lt") + " " + v + " ms"
	case "bodyContains":
		return `Body contains "` + v + `"`
	case "jsonPath":
		return a.Path + " " + or(a.Op, "eq") + val
	case "header":
		if a.Op == "" {
			val = ""
		}
		return "Header " + a.Path + " " + or(a.Op, "exists") + val
	}
	return a.Type
}

// runAssertions checks a response. Expected values may contain variables, for example {{recipient}} or a column of the data rows.
func runAssertions(list []model.Assertion, res *Response, body *lazyJSON, expand func(string) string) []Check {
	var out []Check
	for _, a := range list {
		if !on(a.Enabled) {
			continue
		}
		c := Check{Name: or(a.Name, label(a))}
		want := string(a.Value)
		if expand != nil && strings.Contains(want, "{{") {
			want = expand(want)
			c.Expected = cut(want, 300)
		}
		switch a.Type {
		case "status":
			c.Actual, c.Pass = res.Status, statusMatches(res.Status, a.Op, want)
		case "responseTime":
			c.Actual, c.Pass = res.Timings.Total, compare(res.Timings.Total, true, or(a.Op, "lt"), want)
		case "bodyContains":
			c.Pass = strings.Contains(string(res.Body), want)
		case "jsonPath":
			v, ok := body.get()
			if !ok {
				c.Actual, c.Pass = "(body is not JSON)", a.Op == "notExists"
				break
			}
			got, found := ojson.Lookup(v, a.Path)
			c.Pass = compare(got, found, or(a.Op, "eq"), want)
			if found {
				if c.Actual = cut(ojson.String(got), 300); got == nil {
					c.Actual = "null"
				}
			}
		case "header":
			v, ok := res.Header(a.Path)
			if c.Pass = compare(v, ok, or(a.Op, "exists"), want); ok {
				c.Actual = v
			}
		default:
			c.Error = "Unknown check type " + a.Type
		}
		out = append(out, c)
	}
	return out
}

// pickValue reads a value from a response: a JSON path, header, regular expression or the status.
func pickValue(from, path string, res *Response, body *lazyJSON) (any, bool) {
	switch from {
	case "header":
		return res.Header(path)
	case "status":
		return strconv.Itoa(res.Status), true
	case "regex":
		m := compile(path)
		if m == nil {
			return nil, false
		}
		g := m(string(res.Body))
		if g == nil {
			return nil, false
		}
		return g[min(1, len(g)-1)], true
	}
	v, ok := body.get()
	if !ok {
		return nil, false
	}
	return ojson.Lookup(v, path)
}

func runExtract(rules []model.Extract, res *Response, body *lazyJSON) map[string]string {
	out := map[string]string{}
	for _, x := range rules {
		if !on(x.Enabled) || x.Var == "" {
			continue
		}
		if v, ok := pickValue(x.From, x.Path, res, body); ok {
			if out[x.Var] = ojson.String(v); v == nil {
				out[x.Var] = "null"
			}
		}
	}
	return out
}

// CorrelationValue is the id a later delivery report will carry, taken from the response.
func CorrelationValue(r *model.Request, res *Response) string {
	c := r.Callback
	if c.CorrelateBy != "response" || c.Path == "" || res.Err != "" {
		return ""
	}
	v, ok := pickValue(c.From, c.Path, res, &lazyJSON{body: res.Body})
	if !ok {
		return ""
	}
	if l, isList := v.([]any); isList && len(l) > 0 {
		v = l[0]
	}
	switch v.(type) {
	case nil, *ojson.Object, []any:
		return ""
	}
	return ojson.String(v)
}
