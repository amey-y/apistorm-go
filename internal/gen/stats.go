package gen

import (
	"slices"
	"strconv"
)

// Counts is what the app under test should report for a group of rows.
// Rows = Valid + Invalid + Duplicate + Blank, and Valid = OptedOut + Blacklisted + ToSend.
type Counts struct {
	Valid       int64  `json:"valid"` // the first copy of a well-formed number
	Invalid     int64  `json:"invalid"`
	Duplicate   int64  `json:"duplicate"` // later copies
	Blank       int64  `json:"blank"`
	OptedOut    int64  `json:"opted_out"`
	Blacklisted int64  `json:"blacklisted"`
	ToSend      int64  `json:"to_send"`
	BadContent  int64  `json:"to_send_bad_content"` // the part of ToSend with a content problem
	SMSParts    *int64 `json:"sms_parts,omitempty"` // for ToSend; only when the file holds messages
}

type Group struct {
	Group string `json:"group"`
	Item  string `json:"item"`
	Rows  int64  `json:"rows"`
	*Counts
}

type tally struct {
	rows, parts int64
	Counts
}

const (
	rowValid = iota
	rowInvalid
	rowDuplicate
	rowBlank
)

// Stats counts rows while they are written, so the summary needs no second pass.
type Stats struct {
	g         *Generator
	countries []tally // the last one is for rows without a usable number
	templates []tally // the last two are for missing and unknown IDs
	encodings [3]tally
	parts     []tally
	problems  map[string]*tally
	copies    []int64 // duplicate rows whose number is on each list
}

func (g *Generator) NewStats() *Stats {
	st := &Stats{g: g, countries: make([]tally, len(g.Spec.Countries)+1), problems: map[string]*tally{}, copies: make([]int64, len(g.lists)+1)}
	if g.msgs != nil {
		st.templates = make([]tally, len(g.msgs)+2)
	}
	return st
}

func (t *tally) add(kind, list, parts int, badContent bool) {
	t.rows++
	switch kind {
	case rowInvalid:
		t.Invalid++
		return
	case rowDuplicate:
		t.Duplicate++
		return
	case rowBlank:
		t.Blank++
		return
	}
	t.Valid++
	switch list {
	case 1:
		t.OptedOut++
	case 2:
		t.Blacklisted++
	default:
		t.ToSend++
		t.parts += int64(parts)
		if badContent {
			t.BadContent++
		}
	}
}

func (st *Stats) count(r *Row) {
	g := st.g
	list, country := 0, len(st.countries)-1
	if r.kind == rowValid || r.kind == rowDuplicate {
		country = g.segs[r.seg].country
		if l := g.listOf(r.rank); l > 0 {
			if r.kind == rowDuplicate {
				st.copies[l]++
			} else if g.lists[l-1].Kind == OptOut {
				list = 1
			} else {
				list = 2
			}
		}
	}
	parts, bad := 0, r.content != ""
	if g.msgs != nil {
		info := SMS(r.Cells[1])
		parts = info.Parts
		t := r.tmpl
		switch r.content {
		case "missing_template_id":
			t = len(g.msgs)
		case "unknown_template_id":
			t = len(g.msgs) + 1
		}
		enc := 0
		if info.Unicode {
			enc = 1
		} else if parts == 0 {
			enc = 2
		}
		for len(st.parts) <= parts {
			st.parts = append(st.parts, tally{})
		}
		st.templates[t].add(r.kind, list, parts, bad)
		st.encodings[enc].add(r.kind, list, parts, bad)
		st.parts[parts].add(r.kind, list, parts, bad)
	}
	st.countries[country].add(r.kind, list, parts, bad)
	for _, p := range [2]string{r.problem, r.content} {
		if p == "" {
			continue
		}
		t := st.problems[p]
		if t == nil {
			t = &tally{}
			st.problems[p] = t
		}
		t.add(r.kind, list, parts, bad)
	}
}

// Groups returns the totals, then the same counts split in several ways.
func (st *Stats) Groups() []Group {
	g := st.g
	out := []Group{}
	put := func(group, item string, t tally) {
		if t.rows == 0 {
			return
		}
		for i := range out { // repeated country codes and template IDs are one item
			if o := &out[i]; o.Group == group && o.Item == item {
				o.Rows += t.rows
				o.Counts.merge(&t)
				return
			}
		}
		c := t.Counts
		if g.msgs != nil {
			c.SMSParts = &t.parts
		}
		out = append(out, Group{group, item, t.rows, &c})
	}
	var all tally
	for _, t := range st.countries {
		all.rows += t.rows
		all.parts += t.parts
		all.Counts.merge(&t)
	}
	put("all", "", all)
	for i, t := range st.countries {
		if i < len(g.Spec.Countries) {
			put("country", plus(g.Spec.Countries[i].Code), t)
		} else {
			put("country", "(invalid or blank number)", t)
		}
	}
	for i, t := range st.templates {
		switch i - len(g.msgs) {
		case 0:
			put("template", "(missing ID)", t)
		case 1:
			put("template", "(unknown ID)", t)
		default:
			put("template", string(g.msgs[i].id), t)
		}
	}
	for i, t := range st.encodings {
		put("encoding", []string{"GSM-7", "Unicode", "(blank message)"}[i], t)
	}
	for i, t := range st.parts {
		put("parts_per_message", strconv.Itoa(i), t)
	}
	var names []string
	for p := range st.problems {
		names = append(names, p)
	}
	slices.Sort(names)
	for _, p := range names {
		put("problem", p, *st.problems[p])
	}
	for i, l := range g.lists {
		out = append(out, Group{Group: l.Kind + "_file", Item: "in_campaign", Rows: l.InCampaign},
			Group{Group: l.Kind + "_file", Item: "not_in_campaign", Rows: l.NotInCampaign},
			Group{Group: l.Kind + "_file", Item: "duplicate_rows_in_campaign", Rows: st.copies[i+1]})
	}
	return out
}

func (c *Counts) merge(t *tally) {
	c.Valid += t.Valid
	c.Invalid += t.Invalid
	c.Duplicate += t.Duplicate
	c.Blank += t.Blank
	c.OptedOut += t.OptedOut
	c.Blacklisted += t.Blacklisted
	c.ToSend += t.ToSend
	c.BadContent += t.BadContent
	if c.SMSParts != nil {
		*c.SMSParts += t.parts
	}
}
