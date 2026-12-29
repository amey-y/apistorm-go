package gen

import (
	"fmt"
	"math"
	"regexp"
	"strings"
	"testing"
)

func build(t *testing.T, s Spec) *Generator {
	t.Helper()
	g, err := tryBuild(s)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

func tryBuild(s Spec) (*Generator, error) {
	if s.Seed == 0 {
		s.Seed = 42
	}
	if err := s.Normalize(50_000_000); err != nil {
		return nil, err
	}
	return New(&s)
}

func phones(g *Generator) []string {
	var r Row
	out := make([]string, 0, g.Rows())
	for i := range g.Rows() {
		g.Row(i, &r)
		out = append(out, string(r.Cells[0]))
	}
	return out
}

func distinct(in []string) int {
	m := make(map[string]bool, len(in))
	for _, s := range in {
		m[s] = true
	}
	return len(m)
}

func TestPermIsReversibleBijection(t *testing.T) {
	for _, n := range []int64{1, 2, 3, 5, 7, 8, 9, 10, 100, 1000, 1024, 1025, 65537} {
		for key := range uint64(5) {
			p := newPerm(n, mix(key))
			seen := make([]bool, n)
			for i := range n {
				v := p.at(i)
				if v < 0 || v >= n || seen[v] {
					t.Fatalf("n=%d key=%d: %d -> %d is out of range or repeated", n, key, i, v)
				}
				seen[v] = true
				if p.indexOf(v) != i {
					t.Fatalf("n=%d: inverse of %d is %d, want %d", n, v, p.indexOf(v), i)
				}
			}
		}
	}
	p := newPerm(1e15-7, 99)
	for i := range int64(100000) {
		if p.indexOf(p.at(i*9999999)) != i*9999999 {
			t.Fatal("inverse fails on a large range")
		}
	}
}

func TestStrataRanksMatchCounting(t *testing.T) {
	for _, c := range [][2]int64{{10, 1}, {10, 10}, {97, 13}, {1000, 999}, {1000, 50}, {5, 0}} {
		s := strata{c[0], c[1], 7}
		count := int64(0)
		for i := range c[0] {
			before, marked := s.at(i)
			if before != count {
				t.Fatalf("%v row %d: before=%d, counted %d", c, i, before, count)
			}
			if marked {
				if s.pos(count) != i {
					t.Fatalf("%v: pos(%d) != %d", c, count, i)
				}
				count++
			}
		}
		if count != c[1] {
			t.Fatalf("%v: marked %d rows", c, count)
		}
	}
}

func TestRandomUniqueAndWellFormed(t *testing.T) {
	p := phones(build(t, Spec{Count: 500_000, Countries: []Country{{Code: "91"}, {Code: "1"}, {Code: "44"}}, Prefixes: []string{"98", "77"}}))
	if distinct(p) != 500_000 {
		t.Fatalf("got %d distinct", distinct(p))
	}
	re := regexp.MustCompile(`^(91|1|44)(98|77)\d{8}$`)
	n := map[string]int{}
	for _, x := range p {
		m := re.FindStringSubmatch(x)
		if m == nil {
			t.Fatalf("bad number %s", x)
		}
		n[m[1]+"/"+m[2]]++
	}
	for k, v := range n {
		if math.Abs(float64(v)-500000.0/6) > 2 {
			t.Errorf("uneven split %s: %d", k, v)
		}
	}
}

// The full range must come out exactly once, which is where a set-based generator slows down most.
func TestFullCapacity(t *testing.T) {
	p := phones(build(t, Spec{Count: 1000, Countries: []Country{{Code: "91"}}, Prefixes: []string{"987"}, Length: 6}))
	if distinct(p) != 1000 {
		t.Fatal("not unique at full capacity")
	}
	if _, err := tryBuild(Spec{Count: 1001, Countries: []Country{{Code: "91"}}, Prefixes: []string{"987"}, Length: 6}); err == nil {
		t.Fatal("over-capacity count was accepted")
	}
}

func TestDigitsLookRandom(t *testing.T) {
	p := phones(build(t, Spec{Count: 100_000, Countries: []Country{{Code: "91"}}, Prefixes: []string{"98"}}))
	for pos := 4; pos < 12; pos++ {
		var c [10]float64
		var same int
		for i, x := range p {
			c[x[pos]-'0']++
			if i > 0 && x[pos] == p[i-1][pos] {
				same++
			}
		}
		var chi float64
		for _, v := range c {
			chi += (v - 10000) * (v - 10000) / 10000
		}
		if chi > 40 { // 9 degrees of freedom; 40 is far beyond chance
			t.Errorf("digit %d: chi-square %.1f %v", pos, chi, c)
		}
		if same < 9000 || same > 11000 {
			t.Errorf("digit %d repeats in %d of 100000 neighbouring rows", pos, same)
		}
	}
}

// The four problems found in smpp-client's generator.
func TestReferenceProblems(t *testing.T) {
	in := []Country{{Code: "91"}}
	if _, err := tryBuild(Spec{Count: 15, Countries: in, Prefixes: []string{"98", "98"}, Length: 4}); err != nil {
		t.Errorf("repeated prefix: %v", err) // 100 numbers exist, so 15 is fine
	}
	if _, err := tryBuild(Spec{Count: 101, Countries: in, Prefixes: []string{"98", "98"}, Length: 4}); err == nil {
		t.Error("a repeated prefix was counted twice")
	}
	for _, mode := range []string{"sequential", "random"} {
		g := build(t, Spec{Count: 100, Countries: in, Prefixes: []string{"98", "987"}, Length: 4, Mode: mode})
		if d := distinct(phones(g)); d != 100 || len(g.Warnings) != 1 {
			t.Errorf("%s overlap: %d distinct, warnings %v", mode, d, g.Warnings)
		}
	}
	if _, err := tryBuild(Spec{Count: 10, Countries: in, Prefixes: []string{"98"}, Length: 4, Mode: "sequential", Start: 95}); err == nil {
		t.Error("start value near the end was accepted")
	}
	if d := distinct(phones(build(t, Spec{Count: 6_000_000, Countries: in}))); d != 6_000_000 {
		t.Errorf("above 5 million: %d distinct", d)
	}
}

func TestSequential(t *testing.T) {
	p := phones(build(t, Spec{Count: 5, Countries: []Country{{Code: "91"}, {Code: "1", Length: 5}}, Prefixes: []string{"98"}, Length: 6, Mode: "sequential", Start: 7, Style: "+"}))
	if got := strings.Join(p, " "); got != "+91980007 +91980008 +91980009 +198007 +198008" {
		t.Error(got)
	}
	p = phones(build(t, Spec{Count: 4, Countries: []Country{{Code: "91"}}, Prefixes: []string{"98", "77"}, Length: 4, Mode: "sequential", Start: 98}))
	if got := strings.Join(p, " "); got != "919898 919899 917700 917701" {
		t.Error(got)
	}
	p = phones(build(t, Spec{Count: 2, Countries: []Country{{Code: "91"}}, Mode: "sequential"}))
	if p[0] != "911000000000" {
		t.Error("without a prefix, numbers must not start with 0:", p[0])
	}
}

func TestWeightsAndSpill(t *testing.T) {
	g := build(t, Spec{Count: 1000, Countries: []Country{{Code: "91", Weight: 3}, {Code: "44"}}})
	n := 0
	for _, p := range phones(g) {
		if strings.HasPrefix(p, "91") && len(p) == 12 {
			n++
		}
	}
	if n != 750 {
		t.Errorf("weight 3:1 gave %d of 1000", n)
	}
	g = build(t, Spec{Count: 1000, Countries: []Country{{Code: "91", Prefixes: []string{"99"}, Length: 4}, {Code: "44"}}})
	if d := distinct(phones(g)); d != 1000 || len(g.Warnings) != 1 {
		t.Errorf("spill: %d distinct, warnings %v", d, g.Warnings)
	}
}

func TestOverlapAcrossCountries(t *testing.T) {
	// +1 prefix 25 and +12 prefix 5 describe the same numbers when the totals match.
	g := build(t, Spec{Count: 1500, Countries: []Country{{Code: "1", Prefixes: []string{"25", "3"}, Length: 5}, {Code: "12", Length: 4, Prefixes: []string{"5", "6"}}}})
	if d := distinct(phones(g)); d != 1500 || len(g.Warnings) != 1 {
		t.Errorf("%d distinct, warnings %v", d, g.Warnings)
	}
	if _, err := tryBuild(Spec{Count: 10, Countries: []Country{{Code: "1", Prefixes: []string{"2"}, Length: 5}, {Code: "12", Length: 4}}}); err == nil {
		t.Error("a country fully covered by another was accepted")
	}
}

func TestExclusions(t *testing.T) {
	for _, mode := range []string{"random", "sequential"} {
		s := Spec{Count: 997, Countries: []Country{{Code: "91"}}, Prefixes: []string{"987"}, Length: 6, Mode: mode,
			Exclude: []string{"+91 987-005", "0091987000", "91987999", "91987999", "447000000000", "junk", ""}}
		g := build(t, s)
		p := phones(g)
		if distinct(p) != 997 {
			t.Fatalf("%s: %d distinct", mode, distinct(p))
		}
		for _, x := range p {
			if x == "91987005" || x == "91987000" || x == "91987999" {
				t.Errorf("%s: excluded number %s appeared", mode, x)
			}
		}
		s.Count = 998
		if _, err := tryBuild(s); err == nil {
			t.Errorf("%s: exclusions did not reduce the capacity", mode)
		}
	}
}

func TestBadData(t *testing.T) {
	for _, mode := range []string{"random", "sequential"} {
		g := build(t, Spec{Count: 10_000, Countries: []Country{{Code: "91"}}, Prefixes: []string{"98"}, Mode: mode,
			Bad: Bad{Invalid: 5, Duplicate: 3, Blank: 2}})
		p := phones(g)
		bad := map[int64]Issue{}
		kinds := map[string]int{}
		g.EachIssue(func(is Issue) error {
			if _, twice := bad[is.Row]; twice {
				t.Errorf("row %d reported twice", is.Row)
			}
			bad[is.Row] = is
			kinds[is.Kind]++
			return nil
		})
		if len(bad) != 1000 || kinds["duplicate"] != 300 || kinds["blank_number"] != 200 {
			t.Errorf("%s: %d issues %v", mode, len(bad), kinds)
		}
		valid := regexp.MustCompile(`^9198\d{8}$`)
		seen := map[string]bool{}
		last := ""
		for i, x := range p {
			is, isBad := bad[int64(i)+1]
			if !isBad {
				if !valid.MatchString(x) || seen[x] {
					t.Fatalf("%s row %d: unreported problem in %q", mode, i+1, x)
				}
				if mode == "sequential" && x <= last {
					t.Fatalf("sequence broken at row %d", i+1)
				}
				seen[x], last = true, x
				continue
			}
			if is.Value != x {
				t.Fatalf("report says %q, row holds %q", is.Value, x)
			}
			if is.Kind == "duplicate" {
				if p[is.DuplicateOf-1] != x || bad[is.DuplicateOf].Kind != "" {
					t.Fatalf("row %d is not a copy of valid row %d", is.Row, is.DuplicateOf)
				}
			} else if valid.MatchString(x) {
				t.Fatalf("%s value %q is valid", is.Kind, x)
			}
		}
	}
}

func TestMessageLayout(t *testing.T) {
	g := build(t, Spec{Count: 1000, Countries: []Country{{Code: "91"}}, Layout: "message",
		Templates: []Template{{"T1", "Hi {first_name}, code {otp:4} {#var#}"}, {"T2", "Row {seq:5} for {number}"}}, Bad: Bad{Content: 12}})
	issues := map[int64]Issue{}
	kinds := map[string]int{}
	g.EachIssue(func(i Issue) error { issues[i.Row] = i; kinds[i.Kind]++; return nil })
	if len(issues) != 120 || len(kinds) != 6 {
		t.Errorf("issues %d %v", len(issues), kinds)
	}
	t1 := regexp.MustCompile(`^Hi [A-Z][a-z]+, code \d{4} \{#var#\}$`)
	var r Row
	for i := range int64(1000) {
		g.Row(i, &r)
		if issues[i+1].Kind != "" {
			continue
		}
		m, id := string(r.Cells[1]), string(r.Cells[2])
		if id == "T1" && !t1.MatchString(m) || id == "T2" && m != fmt.Sprintf("Row %05d for %s", i+1, r.Cells[0]) {
			t.Fatalf("row %d: id %s does not match %q", i+1, id, m)
		}
	}
}

func TestVariablesAndRepeatability(t *testing.T) {
	f := func(v float64) *float64 { return &v }
	s := Spec{Count: 300, Countries: []Country{{Code: "91"}}, Layout: "variables", BaseDate: "2026-12-28", Columns: []Column{
		{Type: "name"}, {Type: "number", Min: f(5), Max: f(7)}, {Type: "amount", Min: f(1), Max: f(2)}, {Type: "date", Value: "DD/MM/YYYY"},
		{Type: "otp"}, {Type: "url"}, {Type: "text", Value: "x{seq}"}, {Type: "list", Values: []string{"a", "b"}}, {Type: "seq", Length: 4}, {Type: "uuid"}}}
	want := []string{`^91\d{10}$`, `^\w+ \w+$`, `^[567]$`, `^[12]\.\d\d$`, `^\d\d/(12/2026|01/2027)$`, `^\d{6}$`, `^https://example.com/\w{7}$`, `^x\d+$`, `^[ab]$`, `^\d{4}$`,
		`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`}
	a, b := build(t, s), build(t, s)
	s.Seed = 43
	c := build(t, s)
	var ra, rb, rc Row
	differs := 0
	for i := range int64(300) {
		a.Row(i, &ra)
		b.Row(299-i, &rb) // out of order on purpose
		b.Row(i, &rb)
		c.Row(i, &rc)
		for k, w := range want {
			if !regexp.MustCompile(w).Match(ra.Cells[k]) {
				t.Fatalf("column %d: %q does not match %s", k, ra.Cells[k], w)
			}
			if string(ra.Cells[k]) != string(rb.Cells[k]) {
				t.Fatal("same seed gave different rows")
			}
		}
		if string(ra.Cells[0]) != string(rc.Cells[0]) {
			differs++
		}
	}
	if differs < 295 {
		t.Error("a different seed gave the same numbers")
	}
}

func TestRejects(t *testing.T) {
	bad := map[string]Spec{
		"zero count":     {},
		"above cap":      {Count: 50_000_001},
		"letters in cc":  {Count: 1, Countries: []Country{{Code: "9x"}}},
		"cc with zero":   {Count: 1, Countries: []Country{{Code: "091"}}},
		"too long":       {Count: 1, Countries: []Country{{Code: "91"}}, Length: 14},
		"long prefix":    {Count: 1, Prefixes: []string{"12345"}, Length: 5},
		"same cc twice":  {Count: 1, Countries: []Country{{Code: "91"}, {Code: "91"}}},
		"plus, no cc":    {Count: 1, Style: "+"},
		"bad over 100":   {Count: 100, Bad: Bad{Invalid: 60, Blank: 60}},
		"all duplicates": {Count: 100, Bad: Bad{Duplicate: 100}},
		"content alone":  {Count: 100, Bad: Bad{Content: 5}},
		"one variable":   {Count: 1, Layout: "variables", Columns: []Column{{}}},
		"no template":    {Count: 1, Layout: "message"},
		"NaN percentage": {Count: 1, Bad: Bad{Invalid: math.NaN()}},
	}
	for name, s := range bad {
		if _, err := tryBuild(s); err == nil {
			t.Errorf("%s was accepted", name)
		}
	}
}

func BenchmarkRow(b *testing.B) {
	s := Spec{Count: 50_000_000, Seed: 1, Countries: []Country{{Code: "91"}, {Code: "1"}}, Prefixes: []string{"98", "77"}, Bad: Bad{Invalid: 2, Duplicate: 2}}
	s.Normalize(50_000_000)
	g, _ := New(&s)
	var r Row
	for i := range b.N {
		g.Row(int64(i)%s.Count, &r)
	}
}
