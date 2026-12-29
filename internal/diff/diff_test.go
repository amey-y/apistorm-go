package diff

import (
	"fmt"
	"strings"
	"testing"

	"apistorm/internal/ojson"
)

func run(want, got string, r Rules) string {
	res := Compare(Reply{Status: 200, Body: []byte(want)}, Reply{Status: 200, Body: []byte(got)}, r)
	var out []string
	for _, d := range res.Differences {
		s := fmt.Sprintf("%s %s %s>%s", d.Path, d.Kind, ojson.Compact(ojson.From(d.Want)), ojson.Compact(ojson.From(d.Got)))
		if d.Allowed != "" {
			s = "(" + s + ")"
		}
		out = append(out, s)
	}
	return strings.Join(out, "; ")
}

func TestCompare(t *testing.T) {
	for _, x := range []struct {
		name, want, got string
		r               Rules
		out             string
	}{
		{"equal apart from order of keys and spaces", `{"a":1,"b":[1,2]}`, `{ "b":[1,2], "a":1.0 }`, Rules{}, ""},
		{"value, type, missing, added", `{"a":1,"b":"5","c":true}`, `{"a":2,"b":5,"d":null}`, Rules{}, `$.a value 1>2; $.b type "5">5; $.c missing true>null; $.d added null>null`},
		{"large ids keep their digits", `{"id":9007199254740993}`, `{"id":9007199254740992}`, Rules{}, `$.id value 9007199254740993>9007199254740992`},
		{"ignore by name at any depth", `{"x":{"id":1},"id":2}`, `{"x":{"id":5},"id":6}`, Rules{Ignore: []string{"id"}}, `($.x.id value 1>5); ($.id value 2>6)`},
		{"ignore by path", `{"x":{"id":1},"id":2}`, `{"x":{"id":5},"id":6}`, Rules{Ignore: []string{"$.x.id"}}, `($.x.id value 1>5); $.id value 2>6`},
		{"two stars", `{"a":{"b":{"t":1}}}`, `{"a":{"b":{"t":2}}}`, Rules{Ignore: []string{"$.**.t"}}, `($.a.b.t value 1>2)`},
		{"an ignored field may be missing", `{"id":1}`, `{}`, Rules{Ignore: []string{"id"}}, `($.id missing 1>null)`},
		{"type only", `{"id":"a","n":1}`, `{"id":"b","n":"1"}`, Rules{TypeOnly: []string{"id", "n"}}, `($.id value "a">"b"); $.n type 1>"1"`},
		{"tolerance", `{"p":[{"cost":1.00},{"cost":2}]}`, `{"p":[{"cost":1.01},{"cost":3}]}`, Rules{Tolerance: []Tolerance{{Path: "$.p[*].cost", Pct: 2}}}, `($.p[0].cost value 1.00>1.01); $.p[1].cost value 2>3`},
		{"one item more does not shift the others", `[{"n":1},{"n":2},{"n":3}]`, `[{"n":1},{"n":9},{"n":2},{"n":3}]`, Rules{}, `$[1] added null>{"n":9}`},
		{"one item less", `[1,2,3,4]`, `[1,3,4]`, Rules{}, `$[1] missing 2>null`},
		{"changed item", `[{"n":1,"s":"a"},{"n":2,"s":"b"}]`, `[{"n":1,"s":"a"},{"n":2,"s":"c"}]`, Rules{}, `$[1].s value "b">"c"`},
		{"order matters by default", `[1,2]`, `[2,1]`, Rules{}, `$[0] missing 1>null; $[1] added null>1`},
		{"unordered", `{"l":[1,2,3]}`, `{"l":[3,1,2]}`, Rules{Unordered: []Unordered{{Path: "$.l"}}}, ""},
		{"unordered with key", `[{"id":1,"s":"a"},{"id":2,"s":"b"}]`, `[{"id":2,"s":"x"},{"id":1,"s":"a"},{"id":3,"s":"c"}]`, Rules{Unordered: []Unordered{{Path: "$", Key: "id"}}}, `$[0].s value "b">"x"; $[2] added null>{"id":3,"s":"c"}`},
		{"case", `{"s":"OK"}`, `{"s":"ok"}`, Rules{IgnoreCase: true}, `($.s value "OK">"ok")`},
		{"plain text", "OK: 12\nend", "OK: 13\nend", Rules{}, `line 1 value "OK: 12">"OK: 13"`},
		{"plain text with a mask", "OK: 12", "OK: 13", Rules{Mask: []string{`\d+`}}, `(line 1 value "OK: 12">"OK: 13")`},
		{"an id as plain text", "12345", "67890", Rules{}, `line 1 value "12345">"67890"`},
		{"error page instead of JSON", `{"a":1}`, `<html><body>502</body></html>`, Rules{}, `body format "JSON: {\"a\":1}">"XML: <html><body>502</body></html>"`},
		{"empty reply", `{"a":1}`, ``, Rules{}, `body missing "{\"a\":1}">null`},
		{"XML", `<r v="1"><m><id>1</id></m><s>ok</s></r>`, `<?xml version="1.0"?><r v="2"><m><id>1</id></m><m><id>2</id></m><s>ok</s></r>`, Rules{}, `$.r.@v value "1">"2"; $.r.m[1] added null>{"id":"2"}`},
	} {
		if out := run(x.want, x.got, x.r); out != x.out {
			t.Errorf("%s:\n got %s\nwant %s", x.name, out, x.out)
		}
	}
}

func TestStatusHeadersTimeAndErrors(t *testing.T) {
	a := Reply{Status: 200, Headers: [][2]string{{"Content-Type", "a"}}, TimeMs: 100}
	b := Reply{Status: 500, Headers: [][2]string{{"content-type", "b"}}, TimeMs: 190}
	r := Compare(a, b, Rules{Headers: []string{"Content-Type"}, MaxSlowerPct: 50, MaxSlowerMs: 20})
	if r.Count != 3 {
		t.Errorf("%+v", r)
	}
	if r = Compare(a, b, Rules{SkipStatus: true, MaxSlowerPct: 100}); r.Count != 0 || len(r.Differences) != 1 {
		t.Errorf("%+v", r)
	}
	if r = Compare(a, Reply{Err: "ECONNREFUSED"}, Rules{}); r.Count != 1 || r.Differences[0].Kind != "error" {
		t.Errorf("%+v", r)
	}
}

func TestNoiseFindsFieldsThatChangeByThemselves(t *testing.T) {
	first := Reply{Status: 200, Body: []byte(`{"id":"a1","at":"10:00","ok":true,"items":[{"t":1,"s":"x"},{"t":2,"s":"y"}]}`)}
	second := Reply{Status: 200, Body: []byte(`{"id":"b2","at":"10:01","ok":true,"items":[{"t":3,"s":"x"},{"t":4,"s":"y"}]}`)}
	n := Noise(first, second, Rules{})
	if fmt.Sprint(n.TypeOnly) != "[$.id $.at $.items[*].t]" {
		t.Errorf("%v", n)
	}
	other := Reply{Status: 200, Body: []byte(`{"id":5,"at":"11:00","ok":true,"items":[{"t":9,"s":"x"},{"t":9,"s":"z"}]}`)}
	if r := Compare(first, other, Rules{}.With(n)); r.Count != 2 { // the type of id and the value of s
		t.Errorf("%+v", r)
	}
	p1, p2, p3 := Reply{Body: []byte("OK: 8f3a91")}, Reply{Body: []byte("OK: 77b1c0")}, Reply{Body: []byte("ERR: 5")}
	n = Noise(p1, p2, Rules{})
	if Compare(p1, Reply{Body: []byte("OK: 1234ab")}, n).Count != 0 || Compare(p1, p3, n).Count != 1 {
		t.Error("plain text ids")
	}
}

func TestLargeListsStayFast(t *testing.T) {
	var a, b []string
	for i := range 20000 {
		a = append(a, fmt.Sprintf(`{"n":%d}`, i))
		b = append(b, fmt.Sprintf(`{"n":%d}`, i+20000*(i%2)))
	}
	r := Compare(Reply{Body: []byte("[" + strings.Join(a, ",") + "]")}, Reply{Body: []byte("[" + strings.Join(b, ",") + "]")}, Rules{Ignore: []string{"$.x"}})
	if r.Count != 10000 || !r.Truncated || len(r.Differences) != maxDifferences {
		t.Errorf("%d %v %d", r.Count, r.Truncated, len(r.Differences))
	}
}
