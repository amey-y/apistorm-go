package gen

import (
	"fmt"
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestSMSParts(t *testing.T) {
	for _, c := range []struct {
		text         string
		units, parts int
		unicode      bool
	}{
		{"", 0, 0, false},
		{strings.Repeat("a", 160), 160, 1, false},
		{strings.Repeat("a", 161), 161, 2, false},
		{strings.Repeat("a", 306), 306, 2, false},
		{strings.Repeat("a", 307), 307, 3, false},
		{strings.Repeat("é", 160), 160, 1, false},
		{strings.Repeat("€", 80), 160, 1, false},
		{strings.Repeat("€", 81), 162, 2, false},
		{strings.Repeat("a", 152) + "€" + strings.Repeat("a", 152), 306, 3, false}, // € does not fit in the 153rd place
		{"`", 1, 1, true},
		{strings.Repeat("न", 70), 70, 1, true},
		{strings.Repeat("न", 71), 71, 2, true},
		{strings.Repeat("न", 134), 134, 2, true},
		{strings.Repeat("न", 135), 135, 3, true},
		{strings.Repeat("😀", 35), 70, 1, true},
		{strings.Repeat("😀", 67), 134, 3, true}, // 33 per part
	} {
		if got := SMS([]byte(c.text)); got != (SMSInfo{c.units, c.parts, c.unicode}) {
			t.Errorf("%.12q x%d: %+v", c.text, utf8.RuneCountInString(c.text), got)
		}
	}
}

func TestSMSLimits(t *testing.T) {
	g := build(t, Spec{Count: 40, Layout: "message", SMSLimits: true, Templates: []Template{
		{"A", "Hi {name}, code {otp}"}, {"B", "नमस्ते {name:hi}"}, {"C", strings.Repeat("x", 159)}, {"D", strings.Repeat("y", 400)}}})
	want := map[string][]int{"A": {160, 161, 306, 307}, "B": {70, 71, 134, 135}, "C": {160, 161, 306, 307}, "D": {459, 460, 612, 613}}
	var r Row
	for i := range int64(40) {
		g.Row(i, &r)
		info := SMS(r.Cells[1])
		if w := want[string(r.Cells[2])][i/4%4]; info.Units != w {
			t.Errorf("row %d: %d units, want %d", i, info.Units, w)
		}
		if strings.TrimSpace(string(r.Cells[1])) != string(r.Cells[1]) {
			t.Errorf("row %d ends with a space", i)
		}
	}
}

func TestLanguages(t *testing.T) {
	for _, l := range Languages {
		for _, name := range append(append([]string{}, l.first...), l.last...) {
			if !utf8.ValidString(name) || !SMS([]byte(name)).Unicode {
				t.Errorf("%s: name %q is not in the language's script", l.Code, name)
			}
		}
		if len(l.first) < 8 || len(l.last) < 8 || len(l.Samples) != 2 {
			t.Errorf("%s is incomplete", l.Code)
		}
		for _, s := range l.Samples {
			g := build(t, Spec{Count: 50, Layout: "message", Templates: []Template{{"T", s}}, Columns: []Column{{Type: "first_name", Lang: l.Code}}})
			var r Row
			for i := range int64(50) {
				g.Row(i, &r)
				if strings.ContainsAny(string(r.Cells[1]), "{}") {
					t.Fatalf("%s: placeholder left in %s", l.Code, r.Cells[1])
				}
				if !strings.Contains(" "+strings.Join(l.first, " ")+" ", " "+string(r.Cells[3])+" ") {
					t.Fatalf("%s: %q is not one of its names", l.Code, r.Cells[3])
				}
			}
		}
	}
	g := build(t, Spec{Count: 1, Layout: "message", Templates: []Template{{"T", "{name:xx} {otp:hi} {seq:3}"}}, Columns: []Column{{Type: "name", Lang: AnyLang}}})
	var r Row
	g.Row(0, &r)
	if string(r.Cells[1]) != "{name:xx} {otp:hi} 001" {
		t.Errorf("unknown languages must stay as typed: %q", r.Cells[1])
	}
	if _, err := tryBuild(Spec{Count: 1, Columns: []Column{{Type: "name", Lang: "xx"}}}); err == nil {
		t.Error("an unknown column language was accepted")
	}
}

func TestLists(t *testing.T) {
	for _, mode := range []string{"random", "sequential"} {
		s := Spec{Count: 700, Countries: []Country{{Code: "91"}, {Code: "44"}}, Prefixes: []string{"98", "987", "77"}, Length: 5, Mode: mode, Style: "+",
			Exclude: []string{"9198001", "4477999"}, Bad: Bad{Duplicate: 5}, OptOut: List{10, 2000}, Blacklist: List{5, 1200}}
		g := build(t, s)
		campaign := map[string]bool{}
		for _, p := range phones(g) {
			campaign[p] = true
		}
		seen := map[string]bool{"+9198001": true, "+4477999": true}
		var r Row
		for i, l := range g.Lists() {
			in := int64(0)
			for k := range l.Rows() {
				g.ListRow(i, k, &r)
				p := string(r.Cells[0])
				if seen[p] || !regexp.MustCompile(`^\+(91|44)(98|77)\d{3}$`).MatchString(p) {
					t.Fatalf("%s %s: %s is repeated, excluded or malformed", mode, l.Kind, p)
				}
				seen[p] = true
				if campaign[p] {
					in++
				}
			}
			if in != l.InCampaign || l.InCampaign != portion(665, []float64{10, 5}[i]) {
				t.Errorf("%s %s: %d of its numbers are in the campaign, reported %d", mode, l.Kind, in, l.InCampaign)
			}
		}
		// 4000 numbers exist, 2 are excluded and 665 are used.
		s.OptOut.Extra = 4000 - 2 - 665 - 1200
		if _, err := tryBuild(s); err != nil {
			t.Errorf("%s: all spare numbers should be usable: %v", mode, err)
		}
		s.OptOut.Extra++
		if _, err := tryBuild(s); err == nil {
			t.Errorf("%s: more spare numbers than exist were promised", mode)
		}
	}
	if _, err := tryBuild(Spec{Count: 10, OptOut: List{Percent: 60}, Blacklist: List{Percent: 60}}); err == nil {
		t.Error("lists larger than the campaign were accepted")
	}
}

// The lists must not change the campaign, so a tester can add them to an earlier seed.
func TestListsLeaveCampaignAlone(t *testing.T) {
	s := Spec{Count: 500, Bad: Bad{Invalid: 5}}
	a := phones(build(t, s))
	s.OptOut = List{5, 50}
	if strings.Join(a, " ") != strings.Join(phones(build(t, s)), " ") {
		t.Error("adding an opt-out list changed the campaign")
	}
}

// Plays the app under test: it reads the rows from top to bottom, keeps the first copy of each
// well-formed number, applies the lists and adds up the parts. The summary must agree exactly.
func TestSummaryMatchesSimulatedImport(t *testing.T) {
	wellFormed := regexp.MustCompile(`^(91|1)(98|77)\d{4}$`)
	for name, change := range map[string]func(*Spec){
		"random":      func(*Spec) {},
		"sequential":  func(s *Spec) { s.Mode, s.TemplateOrder = "sequential", "random" },
		"limits":      func(s *Spec) { s.SMSLimits = true },
		"mostly bad":  func(s *Spec) { s.Bad = Bad{Invalid: 30, Duplicate: 45, Blank: 15, Content: 50} },
		"no bad data": func(s *Spec) { s.Bad = Bad{} },
		"variables": func(s *Spec) {
			s.Layout, s.Templates, s.Columns = "variables", nil, []Column{{Type: "name"}, {Type: "otp"}}
		},
	} {
		s := Spec{Count: 9000, Countries: []Country{{Code: "91", Weight: 2}, {Code: "1"}}, Prefixes: []string{"98", "77"}, Length: 6, Layout: "message",
			Templates: []Template{{"T1", "Hi {name} {otp}"}, {"T2", "प्रिय {name:hi} {uuid} {uuid}"}, {"T1", "Second text, same ID {url}"}},
			Bad:       Bad{Invalid: 4, Duplicate: 9, Blank: 2, Content: 6}, OptOut: List{8, 100}, Blacklist: List{3, 50}}
		change(&s)
		g := build(t, s)
		lists := []map[string]bool{{}, {}}
		var r Row
		for i, l := range g.Lists() {
			for k := range l.Rows() {
				g.ListRow(i, k, &r)
				lists[i][string(r.Cells[0])] = true
			}
		}
		want := map[string]*[10]int64{}
		add := func(key string, col int, v int64) {
			if want[key] == nil {
				want[key] = &[10]int64{}
			}
			want[key][col] += v
		}
		content := map[int64]bool{}
		g.EachIssue(func(is Issue) error {
			if is.Column != "phone_number" {
				content[is.Row] = true
			}
			return nil
		})
		first := map[string]bool{}
		r.Stats = g.NewStats()
		for i := range g.Rows() {
			g.Row(i, &r)
			phone := string(r.Cells[0])
			keys := []string{"all/"}
			m := wellFormed.FindStringSubmatch(phone)
			if m != nil {
				keys = append(keys, "country/+"+m[1])
			} else {
				keys = append(keys, "country/(invalid or blank number)")
			}
			var info SMSInfo
			if len(r.Cells) > 2 && s.Layout == "message" {
				info = SMS(r.Cells[1])
				id := string(r.Cells[2])
				if id == "" {
					id = "(missing ID)"
				} else if strings.HasPrefix(id, "UNKNOWN") {
					id = "(unknown ID)"
				}
				enc := map[bool]string{true: "Unicode", false: "GSM-7"}[info.Unicode]
				if len(r.Cells[1]) == 0 {
					enc = "(blank message)"
				}
				keys = append(keys, "template/"+id, "encoding/"+enc, fmt.Sprintf("parts_per_message/%d", info.Parts))
			}
			for _, k := range keys {
				add(k, 0, 1)
				switch {
				case phone == "":
					add(k, 4, 1)
				case m == nil:
					add(k, 2, 1)
				case first[phone]:
					add(k, 3, 1)
				default:
					add(k, 1, 1)
					switch {
					case lists[0][phone]:
						add(k, 5, 1)
					case lists[1][phone]:
						add(k, 6, 1)
					default:
						add(k, 7, 1)
						add(k, 9, int64(info.Parts))
						if content[i+1] {
							add(k, 8, 1)
						}
					}
				}
			}
			first[phone] = true
		}
		seen := 0
		for _, x := range r.Stats.Groups() {
			if x.Counts == nil || x.Group == "problem" {
				continue
			}
			got := [10]int64{x.Rows, x.Valid, x.Invalid, x.Duplicate, x.Blank, x.OptedOut, x.Blacklisted, x.ToSend, x.BadContent}
			if x.SMSParts != nil {
				got[9] = *x.SMSParts
			}
			w := want[x.Group+"/"+x.Item]
			if w == nil || *w != got {
				t.Errorf("%s, %s %s: summary %v, simulated import %v", name, x.Group, x.Item, got, w)
			}
			seen++
		}
		if seen != len(want) {
			t.Errorf("%s: %d groups reported, want %d", name, seen, len(want))
		}
	}
}

func TestDuplicatesFollowTheirOriginal(t *testing.T) {
	for _, pct := range []float64{0.1, 10, 60, 99} {
		g := build(t, Spec{Count: 1000, Bad: Bad{Duplicate: pct}})
		g.EachIssue(func(is Issue) error {
			if is.DuplicateOf >= is.Row || is.DuplicateOf < 1 {
				t.Errorf("%v%%: row %d copies row %d", pct, is.Row, is.DuplicateOf)
			}
			return nil
		})
	}
}
