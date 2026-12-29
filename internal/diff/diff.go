// Package diff compares two replies to the same request and says what differs, field by field.
package diff

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"apistorm/internal/ojson"
)

// Rules say which differences are expected. Paths look like $.data[*].id; * stands for one key or
// index, ** for any depth. A bare name such as messageId applies wherever that name appears.
type Rules struct {
	Ignore       []string    `json:"ignore,omitempty"`
	TypeOnly     []string    `json:"typeOnly,omitempty"` // the value may differ, the type may not
	Tolerance    []Tolerance `json:"tolerance,omitempty"`
	Unordered    []Unordered `json:"unordered,omitempty"`
	IgnoreCase   bool        `json:"ignoreCase,omitempty"`
	Mask         []string    `json:"mask,omitempty"`    // regular expressions cut out of plain text, e.g. ids
	Headers      []string    `json:"headers,omitempty"` // response headers to compare
	SkipStatus   bool        `json:"skipStatus,omitempty"`
	MaxSlowerPct float64     `json:"maxSlowerPct,omitempty"` // 0 does not compare the time
	MaxSlowerMs  float64     `json:"maxSlowerMs,omitempty"`  // slower by less than this is always fine
}

type Tolerance struct {
	Path string  `json:"path"`
	Abs  float64 `json:"abs,omitempty"`
	Pct  float64 `json:"pct,omitempty"`
}

type Unordered struct {
	Path string `json:"path"`
	Key  string `json:"key,omitempty"` // items with the same value here belong together
}

// Difference is one deviation from the expected reply. Allowed names the rule that permits it.
type Difference struct {
	Path    string `json:"path"`
	Kind    string `json:"kind"` // error status header time missing added type value format
	Want    any    `json:"want"`
	Got     any    `json:"got"`
	Allowed string `json:"allowed,omitempty"`
}

type Reply struct {
	Status      int
	Headers     [][2]string
	ContentType string
	Body        []byte
	TimeMs      float64
	Err         string
}

type Result struct {
	Differences []Difference `json:"differences,omitempty"`
	Count       int          `json:"count"` // not allowed ones
	Format      string       `json:"format"`
	Truncated   bool         `json:"truncated,omitempty"`
}

const maxDifferences = 1000

func (r *Result) add(d Difference) {
	if d.Allowed == "" {
		r.Count++
	}
	if len(r.Differences) < maxDifferences {
		r.Differences = append(r.Differences, d)
	} else {
		r.Truncated = true
	}
}

/* ------------------------------------------------------------------ paths */

type pattern struct {
	segs []string
	any  bool // a bare name: matches at any depth
}

func parsePattern(p string) pattern {
	p = strings.TrimSpace(p)
	root := strings.HasPrefix(p, "$")
	var segs []string
	for _, s := range ojson.ParsePath(p) {
		segs = append(segs, fmt.Sprint(s))
	}
	return pattern{segs, !root && len(segs) == 1}
}

func parsePatterns(l []string) []pattern {
	var out []pattern
	for _, p := range l {
		if strings.TrimSpace(p) != "" {
			out = append(out, parsePattern(p))
		}
	}
	return out
}

func (p pattern) match(path ojson.Path) bool {
	if p.any {
		return len(path) > 0 && (p.segs[0] == "*" || p.segs[0] == fmt.Sprint(path[len(path)-1]))
	}
	return matchSegs(p.segs, path)
}

func matchSegs(segs []string, path ojson.Path) bool {
	for i, s := range segs {
		if s == "**" {
			for j := i; j <= len(path); j++ {
				if matchSegs(segs[i+1:], path[j:]) {
					return true
				}
			}
			return false
		}
		if i >= len(path) || s != "*" && s != fmt.Sprint(path[i]) {
			return false
		}
	}
	return len(segs) == len(path)
}

func matchAny(l []pattern, path ojson.Path) bool {
	for _, p := range l {
		if p.match(path) {
			return true
		}
	}
	return false
}

/* ------------------------------------------------------------- comparison */

type comparer struct {
	r         Rules
	ignore    []pattern
	typeOnly  []pattern
	tolerance []pattern
	unordered []pattern
	mask      []*regexp.Regexp
	out       *Result
	text      bool
}

// Check reports the first mistake in the rules.
func (r Rules) Check() error {
	for _, m := range r.Mask {
		if _, err := regexp.Compile(m); err != nil {
			return fmt.Errorf("the pattern %q is not a valid regular expression: %v", m, err)
		}
	}
	for _, t := range r.Tolerance {
		if t.Abs < 0 || t.Pct < 0 {
			return fmt.Errorf("the tolerance for %s must not be negative", t.Path)
		}
	}
	return nil
}

func newComparer(r Rules) *comparer {
	c := &comparer{r: r, ignore: parsePatterns(r.Ignore), typeOnly: parsePatterns(r.TypeOnly), out: &Result{Differences: []Difference{}}}
	for _, t := range r.Tolerance {
		c.tolerance = append(c.tolerance, parsePattern(t.Path))
	}
	for _, u := range r.Unordered {
		c.unordered = append(c.unordered, parsePattern(u.Path))
	}
	for _, m := range r.Mask {
		if re, err := regexp.Compile(m); err == nil {
			c.mask = append(c.mask, re)
		}
	}
	return c
}

// Compare finds out how got deviates from want.
func Compare(want, got Reply, r Rules) *Result {
	c := newComparer(r)
	c.out.Format = "none"
	if want.Err != "" || got.Err != "" {
		if want.Err != got.Err {
			c.out.add(Difference{Path: "request", Kind: "error", Want: orNil(want.Err), Got: orNil(got.Err)})
		}
		return c.out
	}
	if want.Status != got.Status {
		d := Difference{Path: "status", Kind: "status", Want: want.Status, Got: got.Status}
		if r.SkipStatus {
			d.Allowed = "status is not compared"
		}
		c.out.add(d)
	}
	for _, h := range r.Headers {
		if h = strings.TrimSpace(h); h != "" {
			if a, b := header(want, h), header(got, h); a != b {
				c.out.add(Difference{Path: "header " + h, Kind: "header", Want: orNil(a), Got: orNil(b)})
			}
		}
	}
	if slower := got.TimeMs - want.TimeMs; r.MaxSlowerPct > 0 && slower > r.MaxSlowerMs && slower > want.TimeMs*r.MaxSlowerPct/100 {
		c.out.add(Difference{Path: "time", Kind: "time", Want: math.Round(want.TimeMs*10) / 10, Got: math.Round(got.TimeMs*10) / 10})
	}
	c.bodies(want, got)
	return c.out
}

func orNil(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func header(r Reply, name string) string {
	var v []string
	for _, h := range r.Headers {
		if strings.EqualFold(h[0], name) {
			v = append(v, h[1])
		}
	}
	return strings.Join(v, ", ")
}

func parse(b []byte) (v any, format string) {
	t := bytes.TrimSpace(bytes.TrimPrefix(b, []byte("\xef\xbb\xbf")))
	if len(t) == 0 {
		return nil, "empty"
	}
	if v, err := ojson.Parse(t); err == nil {
		return v, "JSON"
	}
	if t[0] == '<' {
		if v, err := parseXML(t); err == nil {
			return v, "XML"
		}
	}
	if bytes.IndexByte(b, 0) >= 0 {
		return nil, "binary"
	}
	return nil, "text"
}

func (c *comparer) bodies(want, got Reply) {
	a, fa := parse(want.Body)
	b, fb := parse(got.Body)
	c.out.Format = fa
	scalar := func(v any) bool {
		switch v.(type) {
		case *ojson.Object, []any:
			return false
		}
		return true
	}
	switch {
	case fa == "JSON" && fb == "JSON" && !(scalar(a) && scalar(b)):
		c.value(nil, a, b)
	case fa == "XML" && fb == "XML":
		a, b = harmonise(a, b)
		c.value(nil, a, b)
	case fa == "binary" || fb == "binary":
		if !bytes.Equal(want.Body, got.Body) {
			c.out.add(Difference{Path: "body", Kind: "value", Want: fmt.Sprintf("%d bytes", len(want.Body)), Got: fmt.Sprintf("%d bytes", len(got.Body))})
		}
	case fa != fb && fa != "empty" && fb != "empty" && (fa == "XML" || fb == "XML" || !scalar(a) || !scalar(b)):
		// one server sent JSON and the other an error page, for example
		c.out.add(Difference{Path: "body", Kind: "format", Want: fa + ": " + clip(want.Body), Got: fb + ": " + clip(got.Body)})
	case fa == "empty" && fb == "empty":
	case fa == "empty":
		c.out.add(Difference{Path: "body", Kind: "added", Got: clip(got.Body)})
	case fb == "empty":
		c.out.add(Difference{Path: "body", Kind: "missing", Want: clip(want.Body)})
	default:
		c.out.Format, c.text = "text", true
		c.list(nil, lines(want.Body), lines(got.Body))
	}
}

func clip(b []byte) string {
	if r := []rune(string(b)); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return string(b)
}

func lines(b []byte) []any {
	out := []any{}
	for _, l := range strings.Split(strings.TrimRight(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n"), "\n") {
		out = append(out, l)
	}
	return out
}

func typeName(v any) string {
	switch v.(type) {
	case nil:
		return "null"
	case bool:
		return "boolean"
	case json.Number:
		return "number"
	case string:
		return "text"
	case []any:
		return "list"
	}
	return "object"
}

func (c *comparer) show(p ojson.Path) string {
	if c.text {
		if n, ok := p[len(p)-1].(int); ok {
			return "line " + strconv.Itoa(n+1)
		}
	}
	return p.String()
}

func (c *comparer) diff(p ojson.Path, kind string, want, got any, allowed string) {
	c.out.add(Difference{Path: c.show(p), Kind: kind, Want: want, Got: got, Allowed: allowed})
}

func join(p ojson.Path, s any) ojson.Path { return append(p[:len(p):len(p)], s) }

var idLike = regexp.MustCompile(`[0-9A-Za-z_-]*[0-9][0-9A-Za-z_-]*`)

func (c *comparer) norm(s string) string {
	for _, m := range c.mask {
		s = m.ReplaceAllString(s, "•")
	}
	if c.r.IgnoreCase {
		s = strings.ToLower(s)
	}
	return s
}

func (c *comparer) value(p ojson.Path, a, b any) {
	if matchAny(c.ignore, p) {
		if !ojson.Equal(a, b) {
			c.diff(p, "value", a, b, "ignored")
		}
		return
	}
	if ta, tb := typeName(a), typeName(b); ta != tb {
		c.diff(p, "type", a, b, "")
		return
	}
	switch x := a.(type) {
	case *ojson.Object:
		c.object(p, x, b.(*ojson.Object))
		return
	case []any:
		c.list(p, x, b.([]any))
		return
	}
	if ojson.Equal(a, b) {
		return
	}
	allowed := ""
	switch x := a.(type) {
	case string:
		y := b.(string)
		if c.norm(x) == c.norm(y) {
			allowed = "same apart from masked parts or case"
		} else if matchAny(c.typeOnly, p) && (!c.text || idLike.ReplaceAllString(x, "#") == idLike.ReplaceAllString(y, "#")) {
			allowed = "only the type is compared"
		}
	case json.Number:
		if matchAny(c.typeOnly, p) {
			allowed = "only the type is compared"
		}
		for i, t := range c.tolerance {
			if t.match(p) {
				fa, _ := x.Float64()
				fb, _ := b.(json.Number).Float64()
				if d := math.Abs(fa - fb); d <= c.r.Tolerance[i].Abs || d <= math.Abs(fa)*c.r.Tolerance[i].Pct/100 {
					allowed = "within the tolerance"
				}
			}
		}
	default:
		if matchAny(c.typeOnly, p) {
			allowed = "only the type is compared"
		}
	}
	c.diff(p, "value", a, b, allowed)
}

func (c *comparer) one(p ojson.Path, kind string, want, got any) {
	allowed := ""
	if matchAny(c.ignore, p) {
		allowed = "ignored"
	}
	c.diff(p, kind, want, got, allowed)
}

func (c *comparer) object(p ojson.Path, a, b *ojson.Object) {
	for _, k := range a.Keys {
		if v, has := b.Get(k); has {
			c.value(join(p, k), a.V(k), v)
		} else {
			c.one(join(p, k), "missing", a.V(k), nil)
		}
	}
	for _, k := range b.Keys {
		if !a.Has(k) {
			c.one(join(p, k), "added", nil, b.V(k))
		}
	}
}

// list pairs up the items of two lists, so that one item too many is reported once and does not shift all others.
func (c *comparer) list(p ojson.Path, a, b []any) {
	for i, u := range c.unordered {
		if u.match(p) {
			c.unorderedList(p, a, b, c.r.Unordered[i].Key)
			return
		}
	}
	lo := 0
	for lo < len(a) && lo < len(b) && c.same(p, lo, a[lo], b[lo]) {
		c.value(join(p, lo), a[lo], b[lo]) // reports the allowed differences
		lo++
	}
	ea, eb := len(a), len(b)
	for ea > lo && eb > lo && c.same(p, ea-1, a[ea-1], b[eb-1]) {
		ea--
		eb--
	}
	c.middle(p, a, b, lo, ea, eb)
	for i := range len(a) - ea {
		c.value(join(p, eb+i), a[ea+i], b[eb+i])
	}
}

func (c *comparer) middle(p ojson.Path, a, b []any, lo, ea, eb int) {
	n, m := ea-lo, eb-lo
	var pairs [][2]int // items that are the same on both sides
	if n > 0 && m > 0 && n*m <= 1_000_000 {
		sa, sb := make([]string, n), make([]string, m)
		for i := range sa {
			sa[i] = c.signature(join(p, lo+i), a[lo+i])
		}
		for i := range sb {
			sb[i] = c.signature(join(p, lo+i), b[lo+i])
		}
		// longest common subsequence
		w := m + 1
		t := make([]int32, (n+1)*w)
		for i := n - 1; i >= 0; i-- {
			for j := m - 1; j >= 0; j-- {
				if sa[i] == sb[j] {
					t[i*w+j] = t[(i+1)*w+j+1] + 1
				} else {
					t[i*w+j] = max(t[(i+1)*w+j], t[i*w+j+1])
				}
			}
		}
		for i, j := 0, 0; i < n && j < m; {
			switch {
			case sa[i] == sb[j]:
				pairs = append(pairs, [2]int{lo + i, lo + j})
				i++
				j++
			case t[(i+1)*w+j] >= t[i*w+j+1]:
				i++
			default:
				j++
			}
		}
	}
	i, j := lo, lo
	for _, x := range append(pairs, [2]int{ea, eb}) {
		c.gap(p, a, b, i, x[0], j, x[1])
		if x[0] < ea {
			c.value(join(p, x[1]), a[x[0]], b[x[1]])
		}
		i, j = x[0]+1, x[1]+1
	}
}

// gap compares items without an equal partner by position; what is left over is missing or added.
func (c *comparer) gap(p ojson.Path, a, b []any, i, ie, j, je int) {
	for ; i < ie && j < je; i, j = i+1, j+1 {
		c.value(join(p, j), a[i], b[j])
	}
	for ; i < ie; i++ {
		c.one(join(p, i), "missing", a[i], nil)
	}
	for ; j < je; j++ {
		c.one(join(p, j), "added", nil, b[j])
	}
}

func (c *comparer) unorderedList(p ojson.Path, a, b []any, key string) {
	id := func(i int, v any) string {
		if key != "" {
			if x, found := ojson.Lookup(v, key); found {
				return ojson.Compact(x)
			}
		}
		return c.signature(join(p, i), v)
	}
	at := map[string][]int{}
	for j, v := range b {
		k := id(j, v)
		at[k] = append(at[k], j)
	}
	used := make([]bool, len(b))
	var rest []int
	for i, v := range a {
		k := id(i, v)
		if l := at[k]; len(l) > 0 {
			at[k], used[l[0]] = l[1:], true
			c.value(join(p, l[0]), v, b[l[0]])
		} else {
			rest = append(rest, i)
		}
	}
	for j := range b {
		if used[j] {
			continue
		}
		if key == "" && len(rest) > 0 {
			c.value(join(p, j), a[rest[0]], b[j])
			rest = rest[1:]
		} else {
			c.one(join(p, j), "added", nil, b[j])
		}
	}
	for _, i := range rest {
		c.one(join(p, i), "missing", a[i], nil)
	}
}

func (c *comparer) same(p ojson.Path, i int, a, b any) bool {
	q := join(p, i)
	return c.signature(q, a) == c.signature(q, b)
}

// signature is equal for two values when the rules allow every difference between them. Numbers with a
// tolerance count as equal here; the later comparison looks at them exactly.
func (c *comparer) signature(p ojson.Path, v any) string {
	var sb strings.Builder
	c.sign(&sb, p, v)
	return sb.String()
}

func (c *comparer) sign(sb *strings.Builder, p ojson.Path, v any) {
	if matchAny(c.ignore, p) {
		sb.WriteByte('~')
		return
	}
	switch x := v.(type) {
	case *ojson.Object:
		keys := slices.Clone(x.Keys)
		slices.Sort(keys)
		sb.WriteByte('{')
		for _, k := range keys {
			if q := join(p, k); !matchAny(c.ignore, q) {
				sb.WriteString(strconv.Quote(k))
				c.sign(sb, q, x.V(k))
				sb.WriteByte(',')
			}
		}
		sb.WriteByte('}')
	case []any:
		parts := make([]string, len(x))
		for i, e := range x {
			parts[i] = c.signature(join(p, i), e)
		}
		if matchAny(c.unordered, p) {
			slices.Sort(parts)
		}
		sb.WriteString("[" + strings.Join(parts, ",") + "]")
	case string:
		if matchAny(c.typeOnly, p) {
			if x = "text"; c.text {
				x = idLike.ReplaceAllString(v.(string), "#")
			}
		}
		sb.WriteString(strconv.Quote(c.norm(x)))
	default:
		if matchAny(c.typeOnly, p) || matchAny(c.tolerance, p) {
			sb.WriteString(typeName(v))
		} else {
			sb.WriteString(ojson.Canonical(v))
		}
	}
}

/* ------------------------------------------------------------------ noise */

// Noise turns the differences between two replies of the same server into rules: these fields change by themselves.
func Noise(first, second Reply, r Rules) (extra Rules) {
	seen := map[string]bool{}
	for _, d := range Compare(first, second, r).Differences {
		if d.Allowed != "" || d.Kind == "status" || d.Kind == "error" || d.Kind == "time" || d.Kind == "format" || strings.HasPrefix(d.Path, "header ") || d.Path == "body" {
			continue
		}
		p := general(d.Path)
		if seen[p] {
			continue
		}
		seen[p] = true
		if d.Kind == "value" {
			extra.TypeOnly = append(extra.TypeOnly, p)
		} else {
			extra.Ignore = append(extra.Ignore, p)
		}
	}
	return extra
}

var index = regexp.MustCompile(`\[\d+\]`)

func general(p string) string {
	if n, found := strings.CutPrefix(p, "line "); found { // lines of plain text are items of a list
		i, _ := strconv.Atoi(n)
		return "$[" + strconv.Itoa(i-1) + "]"
	}
	return index.ReplaceAllString(p, "[*]")
}

func (r Rules) With(x Rules) Rules {
	r.Ignore = append(slices.Clone(r.Ignore), x.Ignore...)
	r.TypeOnly = append(slices.Clone(r.TypeOnly), x.TypeOnly...)
	r.Tolerance = append(slices.Clone(r.Tolerance), x.Tolerance...)
	r.Unordered = append(slices.Clone(r.Unordered), x.Unordered...)
	r.Mask = append(slices.Clone(r.Mask), x.Mask...)
	r.Headers = append(slices.Clone(r.Headers), x.Headers...)
	r.IgnoreCase = r.IgnoreCase || x.IgnoreCase
	r.SkipStatus = r.SkipStatus || x.SkipStatus
	if x.MaxSlowerPct > 0 {
		r.MaxSlowerPct, r.MaxSlowerMs = x.MaxSlowerPct, x.MaxSlowerMs
	}
	return r
}

/* -------------------------------------------------------------------- XML */

// parseXML turns a document into objects: attributes become "@name", repeated elements a list.
func parseXML(b []byte) (any, error) {
	d := xml.NewDecoder(bytes.NewReader(b))
	d.CharsetReader = func(_ string, in io.Reader) (io.Reader, error) { return in, nil }
	root := ojson.New()
	if err := readXML(d, root, 0); err != nil {
		return nil, err
	}
	if root.Len() == 0 {
		return nil, fmt.Errorf("no element")
	}
	return root, nil
}

func readXML(d *xml.Decoder, into *ojson.Object, depth int) error {
	if depth > 200 {
		return fmt.Errorf("nested too deeply")
	}
	var text strings.Builder
	for {
		t, err := d.Token()
		if err == io.EOF && depth == 0 {
			return nil
		}
		if err != nil {
			return err
		}
		switch x := t.(type) {
		case xml.CharData:
			text.Write(x)
		case xml.EndElement:
			if s := strings.TrimSpace(text.String()); s != "" {
				into.Set("#text", s)
			}
			return nil
		case xml.StartElement:
			el := ojson.New()
			for _, a := range x.Attr {
				el.Set("@"+a.Name.Local, a.Value)
			}
			if err := readXML(d, el, depth+1); err != nil {
				return err
			}
			var v any = el
			if el.Len() == 0 {
				v = ""
			} else if el.Len() == 1 && el.Has("#text") {
				v = el.V("#text")
			}
			switch old := into.V(x.Name.Local).(type) {
			case nil:
				into.Set(x.Name.Local, v)
			case []any:
				into.Set(x.Name.Local, append(old, v))
			default:
				into.Set(x.Name.Local, []any{old, v})
			}
		}
	}
}

// harmonise makes an element that is repeated on one side only a list on both sides, and gives
// elements the same shape when only one of them has attributes or children.
func harmonise(a, b any) (any, any) {
	la, isA := a.([]any)
	lb, isB := b.([]any)
	if isA != isB {
		if isA {
			lb = []any{b}
		} else {
			la = []any{a}
		}
		isA = true
	}
	if isA {
		for i := range min(len(la), len(lb)) {
			la[i], lb[i] = harmonise(la[i], lb[i])
		}
		return la, lb
	}
	oa, isA := a.(*ojson.Object)
	ob, isB := b.(*ojson.Object)
	wrap := func(v any) *ojson.Object {
		o := ojson.New()
		if v != "" {
			o.Set("#text", v)
		}
		return o
	}
	if isA && !isB {
		ob, isB = wrap(b), true
	} else if isB && !isA {
		oa, isA = wrap(a), true
	}
	if !isA {
		return a, b
	}
	for _, k := range oa.Keys {
		if v, has := ob.Get(k); has {
			x, y := harmonise(oa.V(k), v)
			oa.Set(k, x)
			ob.Set(k, y)
		}
	}
	return oa, ob
}
