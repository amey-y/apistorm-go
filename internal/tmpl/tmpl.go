// Package tmpl resolves {{variables}} and dynamic values such as {{$uuid}}.
package tmpl

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	mrand "math/rand/v2"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"apistorm/internal/model"
)

// Ctx is the variable context of one request. The first layer that has a name wins.
type Ctx struct {
	Layers       []map[string]string
	RequestID    string // created on first use of {{$requestId}} or {{$callbackUrl}}
	Iteration    int
	VU           int
	CallbackBase func(bin string) string
	Raw          bool                        // leave everything as typed (exports)
	Extra        func(string) (string, bool) // more names, e.g. request.body.x in mock replies
	Frozen       *Frozen                     // share generated values between several sends
	seen         map[string]int
}

// Frozen remembers generated values, so that the same request sent to several hosts carries the
// same ids and random values. The n-th use of an expression gets the n-th remembered value.
type Frozen struct {
	mu sync.Mutex
	m  map[string][]string
}

func NewFrozen() *Frozen { return &Frozen{m: map[string][]string{}} }

func (f *Frozen) get(expr string, n int, gen func() string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for len(f.m[expr]) <= n {
		f.m[expr] = append(f.m[expr], gen())
	}
	return f.m[expr][n]
}

var (
	first  = []string{"James", "Mary", "Aarav", "Priya", "Liam", "Emma", "Noah", "Olivia", "Arjun", "Sofia", "Kenji", "Amara", "Lucas", "Zara", "Mateo", "Isha"}
	last   = []string{"Smith", "Sharma", "Garcia", "Chen", "Patel", "Mueller", "Kim", "Okafor", "Rossi", "Silva", "Novak", "Ivanova", "Tanaka", "Khan"}
	cities = []string{"Mumbai", "Pune", "London", "Berlin", "Tokyo", "Lagos", "Austin", "Sao Paulo", "Sydney", "Toronto"}
	words  = []string{"alpha", "bravo", "delta", "echo", "nova", "orbit", "pixel", "quartz", "river", "solar", "tango", "vector"}
)

const (
	lower  = "abcdefghijklmnopqrstuvwxyz"
	digits = "0123456789"
	alnum  = "ABCDEFGHIJKLMNOPQRSTUVWXYZ" + lower + digits
	maxLen = 100_000 // longest generated value
)

func pick(a []string) string { return a[mrand.IntN(len(a))] }

func between(a, b int64) int64 {
	if b < a {
		a, b = b, a
	}
	if b-a < 0 || b-a == 1<<63-1 {
		return a
	}
	return a + mrand.Int64N(b-a+1)
}

func str(n int, set string) string {
	b := make([]byte, min(max(n, 0), maxLen))
	for i := range b {
		b[i] = set[mrand.IntN(len(set))]
	}
	return string(b)
}

func argInt(a []string, i, def int) int {
	if i < len(a) {
		if n, err := strconv.ParseFloat(a[i], 64); err == nil {
			return int(n)
		}
	}
	return def
}

func argFloat(a []string, i int, def float64) float64 {
	if i < len(a) {
		if n, err := strconv.ParseFloat(a[i], 64); err == nil {
			return n
		}
	}
	return def
}

// EnvAllowed decides which operating system variables {{$env(NAME)}} may read.
// The server replaces it when people can log in, because the environment may hold secrets.
var EnvAllowed = func(name string) bool { return !strings.HasPrefix(name, "APISTORM_") }

type dynamic struct {
	name, help string
	fn         func(a []string, c *Ctx) string
}

func millis(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000Z") }

var dynamics []dynamic
var byName = map[string]dynamic{}

func init() {
	uuid := func([]string, *Ctx) string { return model.UUID() }
	dynamics = []dynamic{
		{"uuid", "Random UUID v4", uuid},
		{"guid", "Random UUID v4", uuid},
		{"randomUUID", "Random UUID v4", uuid},
		{"requestId", "Per-request UUID (same value everywhere in one request; used for callback correlation)", func(_ []string, c *Ctx) string {
			if c.RequestID == "" {
				c.RequestID = model.UUID()
			}
			return c.RequestID
		}},
		{"callbackUrl", "Callback URL that is auto-correlated to this request, e.g. {{$callbackUrl}} or {{$callbackUrl(orders)}}", func(a []string, c *Ctx) string {
			bin := "default"
			if len(a) > 0 && a[0] != "" {
				bin = a[0]
			}
			base := ""
			if c.CallbackBase != nil {
				base = c.CallbackBase(bin)
			}
			return strings.TrimSuffix(base, "/") + "/cb/" + url.PathEscape(bin) + "/" + byName["requestId"].fn(nil, c)
		}},
		{"timestamp", "Unix seconds", func([]string, *Ctx) string { return strconv.FormatInt(time.Now().Unix(), 10) }},
		{"timestampMs", "Unix milliseconds", func([]string, *Ctx) string { return strconv.FormatInt(time.Now().UnixMilli(), 10) }},
		{"isoTimestamp", "ISO-8601 now", func([]string, *Ctx) string { return millis(time.Now()) }},
		{"date", "YYYY-MM-DD", func([]string, *Ctx) string { return time.Now().UTC().Format("2006-01-02") }},
		{"time", "HH:MM:SS", func([]string, *Ctx) string { return time.Now().Format("15:04:05") }},
		{"seq", "Number of the iteration, starting with 1; {{$seq(6)}} adds zeros in front", func(a []string, c *Ctx) string {
			return fmt.Sprintf("%0*d", min(max(argInt(a, 0, 0), 0), 30), c.Iteration+1)
		}},
		{"randomInt", "{{$randomInt}} or {{$randomInt(1,100)}}", func(a []string, _ *Ctx) string {
			if len(a) >= 2 {
				return strconv.FormatInt(between(int64(argFloat(a, 0, 0)), int64(argFloat(a, 1, 0))), 10)
			}
			return strconv.Itoa(mrand.IntN(1001))
		}},
		{"randomFloat", "{{$randomFloat(1,10,2)}}", func(a []string, _ *Ctx) string {
			lo, hi := 0.0, 1000.0
			if len(a) >= 2 {
				lo, hi = argFloat(a, 0, 0), argFloat(a, 1, 0)
			}
			return strconv.FormatFloat(lo+mrand.Float64()*(hi-lo), 'f', min(max(argInt(a, 2, 2), 0), 20), 64)
		}},
		{"randomString", "{{$randomString(16)}}", func(a []string, _ *Ctx) string { return str(argInt(a, 0, 12), alnum) }},
		{"randomAlpha", "Lowercase letters", func(a []string, _ *Ctx) string { return str(argInt(a, 0, 8), lower) }},
		{"randomDigits", "{{$randomDigits(10)}}", func(a []string, _ *Ctx) string { return str(argInt(a, 0, 6), digits) }},
		{"randomHex", "{{$randomHex(32)}}", func(a []string, _ *Ctx) string {
			n := min(max(argInt(a, 0, 16), 0), maxLen)
			b := make([]byte, (n+1)/2)
			_, _ = rand.Read(b)
			return hex.EncodeToString(b)[:n]
		}},
		{"randomBoolean", "true/false", func([]string, *Ctx) string { return strconv.FormatBool(mrand.IntN(2) == 0) }},
		{"randomFirstName", "First name", func([]string, *Ctx) string { return pick(first) }},
		{"randomLastName", "Last name", func([]string, *Ctx) string { return pick(last) }},
		{"randomFullName", "Full name", func([]string, *Ctx) string { return pick(first) + " " + pick(last) }},
		{"randomEmail", "Email at example.com", func([]string, *Ctx) string {
			return strings.ToLower(pick(first)) + "." + str(6, lower+digits) + "@example.com"
		}},
		{"randomPhone", "Phone number", func([]string, *Ctx) string {
			return fmt.Sprintf("+1%d%d%d", between(200, 999), between(200, 999), between(1000, 9999))
		}},
		{"randomCity", "City", func([]string, *Ctx) string { return pick(cities) }},
		{"randomWord", "Word", func([]string, *Ctx) string { return pick(words) }},
		{"randomItem", "{{$randomItem(a,b,c)}}", func(a []string, _ *Ctx) string {
			if len(a) == 0 {
				return ""
			}
			return pick(a)
		}},
		{"iteration", "Load-test iteration number", func(_ []string, c *Ctx) string { return strconv.Itoa(c.Iteration) }},
		{"vu", "Load-test virtual user number", func(_ []string, c *Ctx) string { return strconv.Itoa(c.VU) }},
		{"env", "{{$env(NAME)}} operating system variable of the server", func(a []string, _ *Ctx) string {
			if len(a) == 0 || !EnvAllowed(a[0]) {
				return ""
			}
			return os.Getenv(a[0])
		}},
	}
	for _, d := range dynamics {
		byName[d.name] = d
	}
}

// Help describes the dynamic values for the page.
func Help() map[string]string {
	m := map[string]string{}
	for _, d := range dynamics {
		m[d.name] = d.help
	}
	return m
}

var call = regexp.MustCompile(`(?s)^\$([A-Za-z_]\w*)\s*(?:\((.*)\))?$`)

// perRequest values differ for every send even when values are shared between hosts.
var perRequest = map[string]bool{"requestId": true, "callbackUrl": true, "iteration": true, "seq": true, "vu": true, "env": true}

func (c *Ctx) dynamic(expr string, depth int) (string, bool) {
	m := call.FindStringSubmatch(expr)
	if m == nil {
		return "", false
	}
	d, ok := byName[m[1]]
	if !ok {
		return "", false
	}
	var args []string
	if strings.TrimSpace(m[2]) != "" {
		for _, a := range strings.Split(m[2], ",") {
			a = strings.TrimSpace(a)
			if a != "" && (a[0] == '"' || a[0] == '\'') {
				a = a[1:]
			}
			if a != "" && (a[len(a)-1] == '"' || a[len(a)-1] == '\'') {
				a = a[:len(a)-1]
			}
			args = append(args, c.expand(a, depth+1))
		}
	}
	if c.Frozen == nil || perRequest[d.name] {
		return d.fn(args, c), true
	}
	if c.seen == nil {
		c.seen = map[string]int{}
	}
	n := c.seen[expr]
	c.seen[expr]++
	return c.Frozen.get(expr, n, func() string { return d.fn(args, c) }), true
}

// Lookup finds a plain variable.
func (c *Ctx) Lookup(name string) (string, bool) {
	for _, l := range c.Layers {
		if v, ok := l[name]; ok {
			return v, true
		}
	}
	if c.Extra != nil {
		return c.Extra(name)
	}
	return "", false
}

// Expand resolves every {{...}} in s. Unknown names stay as typed.
func (c *Ctx) Expand(s string) string { return c.expand(s, 0) }

func (c *Ctx) expand(s string, depth int) string {
	if c.Raw || !strings.Contains(s, "{{") {
		return s
	}
	changed := false
	out := Replace(s, func(expr string) (string, bool) {
		var v string
		var ok bool
		if expr[0] == '$' {
			v, ok = c.dynamic(expr, depth)
		} else {
			v, ok = c.Lookup(expr)
		}
		changed = changed || ok
		return v, ok
	})
	// variables may refer to other variables
	if changed && depth < 4 && len(out) < 10<<20 && strings.Contains(out, "{{") {
		return c.expand(out, depth+1)
	}
	return out
}

// Replace calls fn with the trimmed text of each {{...}}; tokens it declines stay unchanged.
func Replace(s string, fn func(expr string) (string, bool)) string {
	var sb strings.Builder
	for {
		i := strings.Index(s, "{{")
		if i < 0 {
			break
		}
		for i+2 < len(s) && s[i+2] == '{' { // {{{name}} means "{" followed by {{name}}
			i++
		}
		end := strings.IndexAny(s[i+2:], "{}")
		if end < 0 {
			break
		}
		end += i + 2
		expr := strings.TrimSpace(s[i+2 : end])
		if expr == "" || !strings.HasPrefix(s[end:], "}}") {
			sb.WriteString(s[:end])
			s = s[end:]
			if s[0] == '}' {
				sb.WriteByte('}')
				s = s[1:]
			}
			continue
		}
		sb.WriteString(s[:i])
		if v, ok := fn(expr); ok {
			sb.WriteString(v)
		} else {
			sb.WriteString(s[i : end+2])
		}
		s = s[end+2:]
	}
	if sb.Len() == 0 {
		return s
	}
	sb.WriteString(s)
	return sb.String()
}
