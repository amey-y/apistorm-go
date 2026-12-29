package gen

import (
	"fmt"
	"math"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
)

// segment is one continuous range of numbers sharing a country code and prefix.
type segment struct {
	country int
	lead    []byte // country code + prefix
	width   int    // digits after the lead
	lo      int64  // first value of those digits
	size    int64  // how many values
	shuffle perm
	skip    []int64 // sorted positions holding excluded numbers
	first   int64   // rank of this segment's first number among all valid numbers
	n       int64   // how many numbers are taken from it
}

func (s *segment) free() int64 { return s.size - int64(len(s.skip)) }

func (s *segment) appendNumber(dst []byte, k int64) []byte {
	if len(s.skip) > 0 {
		k += int64(sort.Search(len(s.skip), func(i int) bool { return s.skip[i]-int64(i) > k }))
	}
	return appendPadded(append(dst, s.lead...), s.lo+s.shuffle.at(k), s.width)
}

type Issue struct {
	Row         int64  `json:"row"` // 1-based data row, counted across split files
	Kind        string `json:"issue"`
	Column      string `json:"column"`
	Value       string `json:"value"`
	DuplicateOf int64  `json:"duplicate_of,omitempty"`
}

type message struct {
	id    []byte
	parts field
}

type Generator struct {
	Spec     *Spec
	Warnings []string
	Capacity int64 // distinct numbers the settings allow

	headers  []string
	segs     []segment
	order    perm // mixes countries and prefixes in random mode
	valid    int64
	nInvalid int64
	nDup     int64
	nBlank   int64
	badRows  strata
	badFrom  int64 // first row that can be bad
	badKind  perm
	content  strata
	seed     uint64
	base     time.Time
	msgs     []message
	cols     []field
	lists    []ListInfo
	pick     perm // chooses which valid numbers are listed
	spares   []spare
	minTotal int // digits in the shortest number
}

// share splits total by weight without exceeding any limit; what one cannot take goes to the rest.
func share(total int64, weight []float64, limit []int64) []int64 {
	out := make([]int64, len(weight))
	for total > 0 {
		var sum float64
		for i := range out {
			if out[i] < limit[i] {
				sum += weight[i]
			}
		}
		if sum == 0 {
			break
		}
		round, given := total, int64(0)
		for i := range out {
			if out[i] < limit[i] {
				q := min(int64(float64(round)*weight[i]/sum), limit[i]-out[i], total)
				out[i] += q
				total -= q
				given += q
			}
		}
		if given == 0 { // only rounding is left
			for i := range out {
				if total > 0 && out[i] < limit[i] && weight[i] > 0 {
					out[i]++
					total--
				}
			}
		}
	}
	return out
}

func pow10(n int) int64 {
	v := int64(1)
	for range n {
		v *= 10
	}
	return v
}

func portion(count int64, pct float64) int64 {
	if pct <= 0 {
		return 0
	}
	return max(1, int64(math.Round(float64(count)*pct/100)))
}

// New prepares a generator. The spec must already be normalized.
func New(s *Spec) (*Generator, error) {
	g := &Generator{Spec: s, headers: s.Headers(), seed: mix(uint64(s.Seed))}
	g.base, _ = time.Parse(time.DateOnly, s.BaseDate)

	g.nInvalid, g.nDup, g.nBlank = portion(s.Count, s.Bad.Invalid), portion(s.Count, s.Bad.Duplicate), portion(s.Count, s.Bad.Blank)
	bad := g.nInvalid + g.nDup + g.nBlank
	if bad > s.Count {
		return nil, fmt.Errorf("a count of %d is too small for these bad-data percentages", s.Count)
	}
	g.valid = s.Count - bad
	if g.nDup > 0 && g.valid == 0 {
		return nil, fmt.Errorf("duplicates need at least one valid number to copy")
	}
	if g.nDup > 0 { // the first row stays valid, so every duplicate has an earlier row to copy
		g.badFrom = 1
	}
	g.badRows = strata{s.Count - g.badFrom, bad, g.key(1)}
	g.badKind = newPerm(bad, g.key(2))
	g.content = strata{s.Count, portion(s.Count, s.Bad.Content), g.key(3)}
	if g.content.b > 0 && s.Layout != "message" && len(s.Columns) == 0 {
		return nil, fmt.Errorf("bad content needs a message or at least one extra column")
	}

	if err := g.buildSegments(); err != nil {
		return nil, err
	}
	for _, t := range s.Templates {
		g.msgs = append(g.msgs, message{[]byte(t.ID), field{kind: "text", parts: parseText(t.Text)}})
	}
	for i := range s.Columns {
		f := columnField(&s.Columns[i])
		if f.kind == "int" && math.Ceil(f.lo) > math.Floor(f.hi) {
			return nil, fmt.Errorf("column %s has no whole number between its minimum and maximum", s.Columns[i].Header)
		}
		g.cols = append(g.cols, f)
	}
	seen := map[string]bool{}
	for _, h := range g.headers {
		if seen[h] && s.HasHeader() {
			g.warn("The header %q is used more than once.", h)
		}
		seen[h] = true
	}
	return g, nil
}

func (g *Generator) key(n uint64) uint64     { return mix(g.seed ^ n<<32) }
func (g *Generator) warn(f string, a ...any) { g.Warnings = append(g.Warnings, fmt.Sprintf(f, a...)) }
func (g *Generator) rng(row int64, col int) rng {
	return rng(mix(g.seed^uint64(row)*0xd6e8feb86659fd93) + uint64(col)<<40)
}
func (g *Generator) Headers() []string { return g.headers }
func (g *Generator) Rows() int64       { return g.Spec.Count }

// Sample returns n rows spread over the file, in order. n must not exceed the row count.
func (g *Generator) Sample(n int64) func(int64) int64 {
	s := strata{g.Spec.Count, n, g.key(8)}
	return s.pos
}

func (g *Generator) badAt(i int64) (before int64, marked bool) {
	if i < g.badFrom {
		return 0, false
	}
	return g.badRows.at(i - g.badFrom)
}

// Problems reports how many rows get each kind of deliberate problem.
func (g *Generator) Problems() map[string]int64 {
	return map[string]int64{"invalid": g.nInvalid, "duplicate": g.nDup, "blank": g.nBlank, "content": g.content.b}
}

func plus(code string) string {
	if code == "" {
		return "(no country code)"
	}
	return "+" + code
}

func (g *Generator) buildSegments() error {
	s := g.Spec
	type span struct {
		seg    segment
		prefix string
		total  int
		lo, hi int64 // the whole number, as an integer
		seq    int
	}
	var spans []*span
	for ci, c := range s.Countries {
		length, prefixes := c.Length, c.Prefixes
		if length == 0 {
			length = s.Length
		}
		if len(prefixes) == 0 {
			prefixes = s.Prefixes
		}
		if len(prefixes) == 0 {
			prefixes = []string{""}
		}
		for _, p := range prefixes {
			if len(p) >= length {
				return fmt.Errorf("prefix %s must be shorter than the number length %d", p, length)
			}
			w := length - len(p)
			sp := &span{prefix: p, total: length + len(c.Code), seq: len(spans)}
			sp.seg = segment{country: ci, lead: []byte(c.Code + p), width: w, size: pow10(w)}
			if p == "" && !s.LeadingZero { // numbers starting with 0 are not valid mobiles in most places
				sp.seg.lo = pow10(w - 1)
				sp.seg.size -= sp.seg.lo
			}
			lead, _ := strconv.ParseInt("0"+string(sp.seg.lead), 10, 64)
			sp.lo = lead*pow10(w) + sp.seg.lo
			sp.hi = sp.lo + sp.seg.size - 1
			spans = append(spans, sp)
			if g.minTotal == 0 || sp.total < g.minTotal {
				g.minTotal = sp.total
			}
		}
	}

	// Two ranges either nest or do not touch, so dropping nested ones removes every overlap.
	byRange := slices.Clone(spans)
	slices.SortStableFunc(byRange, func(a, b *span) int {
		if a.total != b.total {
			return a.total - b.total
		}
		if a.lo != b.lo {
			return int(max(-1, min(1, a.lo-b.lo)))
		}
		return int(max(-1, min(1, b.hi-a.hi)))
	})
	dropped := map[int]bool{}
	var outer *span
	for _, sp := range byRange {
		if outer != nil && sp.total == outer.total && sp.hi <= outer.hi {
			dropped[sp.seq] = true
			if len(g.Warnings) < 10 {
				g.warn("%s prefix %q was skipped: %s prefix %q already covers those numbers.", plus(s.Countries[sp.seg.country].Code), sp.prefix,
					plus(s.Countries[outer.seg.country].Code), outer.prefix)
			}
			continue
		}
		outer = sp
	}
	groups := make([][]*segment, len(s.Countries))
	for _, sp := range spans {
		if !dropped[sp.seq] {
			groups[sp.seg.country] = append(groups[sp.seg.country], &sp.seg)
		}
	}
	for ci, segs := range groups {
		if len(segs) == 0 {
			return fmt.Errorf("country code %s only covers numbers already covered by another entry; remove one of them", plus(s.Countries[ci].Code))
		}
		for i, seg := range segs {
			if s.Mode == "sequential" {
				if i == 0 && s.Start > seg.lo {
					end := seg.lo + seg.size
					if s.Start >= end {
						return fmt.Errorf("start value %d is too large: country code %s prefix %q leaves %d digits, so it must be below %d",
							s.Start, plus(s.Countries[ci].Code), string(seg.lead[len(s.Countries[ci].Code):]), seg.width, end)
					}
					seg.lo, seg.size = s.Start, end-s.Start
				}
				seg.shuffle = identityPerm(seg.size)
			} else {
				seg.shuffle = newPerm(seg.size, g.key(1000+uint64(ci)<<16+uint64(i)))
			}
		}
	}
	if err := g.exclude(groups); err != nil {
		return err
	}

	limits, weights := make([]int64, len(groups)), make([]float64, len(groups))
	for ci, segs := range groups {
		for _, seg := range segs {
			limits[ci] += seg.free()
		}
		g.Capacity += limits[ci]
		if weights[ci] = s.Countries[ci].Weight; weights[ci] == 0 {
			weights[ci] = 1
		}
	}
	if g.valid > g.Capacity {
		return fmt.Errorf("only %d distinct numbers are possible with these settings, but %d are needed; use more or shorter prefixes, a longer length or a lower start value", g.Capacity, g.valid)
	}
	perCountry := share(g.valid, weights, limits)
	var sum float64
	for _, w := range weights {
		sum += w
	}
	for ci, segs := range groups {
		if perCountry[ci] == limits[ci] && float64(g.valid)*weights[ci]/sum > float64(limits[ci])+1 {
			g.warn("%s can only supply %d numbers, so the rest of its share went to the other country codes.", plus(s.Countries[ci].Code), limits[ci])
		}
		var take []int64
		if s.Mode == "sequential" {
			left := perCountry[ci]
			for _, seg := range segs {
				n := min(left, seg.free())
				take = append(take, n)
				left -= n
			}
		} else {
			w, l := make([]float64, len(segs)), make([]int64, len(segs))
			for i, seg := range segs {
				w[i], l[i] = 1, seg.free()
			}
			take = share(perCountry[ci], w, l)
		}
		for i, seg := range segs {
			if take[i] > 0 {
				seg.n = take[i]
				if len(g.segs) > 0 {
					prev := &g.segs[len(g.segs)-1]
					seg.first = prev.first + prev.n
				}
				g.segs = append(g.segs, *seg)
			}
		}
	}
	g.order = identityPerm(g.valid)
	if s.Mode == "random" && len(g.segs) > 1 {
		g.order = newPerm(g.valid, g.key(4))
	}
	return g.buildLists(groups)
}

var separators = strings.NewReplacer(" ", "", "-", "", "(", "", ")", "", ".", "", "\t", "", "\r", "")

func (g *Generator) exclude(groups [][]*segment) error {
	if len(g.Spec.Exclude) == 0 {
		return nil
	}
	type lead struct {
		digits string
		total  int
	}
	index := map[lead]*segment{}
	var leadLens []int
	for _, segs := range groups {
		for _, seg := range segs {
			index[lead{string(seg.lead), len(seg.lead) + seg.width}] = seg
			if !slices.Contains(leadLens, len(seg.lead)) {
				leadLens = append(leadLens, len(seg.lead))
			}
		}
	}
	bad := 0
	for _, raw := range g.Spec.Exclude {
		n := separators.Replace(strings.TrimSpace(raw))
		if n == "" {
			continue
		}
		n = strings.TrimPrefix(strings.TrimPrefix(n, "+"), "00")
		if len(n) > maxDigits || !digitsRe.MatchString(n) {
			bad++
			continue
		}
		for _, l := range leadLens {
			if l >= len(n) {
				continue
			}
			if seg := index[lead{n[:l], len(n)}]; seg != nil {
				v, _ := strconv.ParseInt(n[l:], 10, 64)
				if v -= seg.lo; v >= 0 && v < seg.size {
					seg.skip = append(seg.skip, seg.shuffle.indexOf(v))
				}
			}
		}
	}
	if bad > 0 {
		g.warn("%d entries in the exclusion list are not phone numbers and were ignored.", bad)
	}
	for _, segs := range groups {
		for _, seg := range segs {
			slices.Sort(seg.skip)
			seg.skip = slices.Compact(seg.skip)
		}
	}
	return nil
}

// appendValid writes the valid number with the given rank and returns its segment.
func (g *Generator) appendValid(dst []byte, rank int64) ([]byte, int) {
	k := g.order.at(rank)
	i := 0
	if len(g.segs) > 1 {
		i = sort.Search(len(g.segs), func(i int) bool { return g.segs[i].first > k }) - 1
	}
	return g.segs[i].appendNumber(dst, k-g.segs[i].first), i
}

// rowOf finds the row holding the valid number with the given rank.
func (g *Generator) rowOf(rank int64) int64 {
	return int64(sort.Search(int(g.Spec.Count), func(i int) bool {
		before, marked := g.badAt(int64(i))
		n := int64(i) - before // valid rows up to and including i, minus one if i is valid
		if marked {
			n--
		}
		return n >= rank
	}))
}

// Row is a reusable buffer for one generated row.
type Row struct {
	Cells  [][]byte
	Issues []Issue // filled only when Detail is set
	Detail bool
	Stats  *Stats // counts the row when set
	phone  []byte

	kind, seg, tmpl  int
	rank             int64
	problem, content string // kinds of deliberate problem, if any
}

func (r *Row) cell(i int) []byte {
	for len(r.Cells) <= i {
		r.Cells = append(r.Cells, nil)
	}
	return r.Cells[i][:0]
}

func (g *Generator) Row(i int64, r *Row) {
	r.Issues = r.Issues[:0]
	r.kind, r.problem, r.content = rowValid, "", ""
	cell := g.appendPhone(r.cell(0), i, r)
	r.Cells[0] = cell
	n := 1
	if g.msgs != nil {
		rnd := g.rng(i, 1)
		t := i % int64(len(g.msgs))
		if g.Spec.TemplateOrder == "random" {
			t = rnd.intn(int64(len(g.msgs)))
		}
		m := &g.msgs[t]
		r.tmpl = int(t)
		r.Cells[1] = m.parts.append(r.cell(1), &rnd, i, cell, g.base)
		if g.Spec.SMSLimits {
			r.Cells[1] = fitSMS(r.Cells[1], i/int64(len(g.msgs))%4)
		}
		r.Cells[2] = append(r.cell(2), m.id...)
		n = 3
	}
	for c := range g.cols {
		rnd := g.rng(i, 2+c)
		r.Cells[n] = g.cols[c].append(r.cell(n), &rnd, i, cell, g.base)
		n++
	}
	r.Cells = r.Cells[:n]
	if g.content.b > 0 {
		if j, marked := g.content.at(i); marked {
			g.spoil(i, j, r)
		}
	}
	if r.Stats != nil {
		r.Stats.count(r)
	}
}

func (g *Generator) appendPhone(dst []byte, i int64, r *Row) []byte {
	style := g.Spec.Style
	before, marked := g.badAt(i)
	if !marked {
		r.rank = i - before
		dst, r.seg = g.appendValid(append(dst, style...), r.rank)
		return dst
	}
	kind := g.badKind.at(before)
	rnd := g.rng(i, 0)
	issue := Issue{Row: i + 1, Column: g.headers[0]}
	switch {
	case kind < g.nInvalid:
		dst, issue.Kind = g.appendInvalid(dst, kind, &rnd, r)
		r.kind = rowInvalid
	case kind < g.nInvalid+g.nDup:
		r.kind, r.rank = rowDuplicate, rnd.intn(i-before) // one of the valid rows above
		dst, r.seg = g.appendValid(append(dst, style...), r.rank)
		issue.Kind = "duplicate"
		if r.Detail {
			issue.DuplicateOf = g.rowOf(r.rank) + 1
		}
	default:
		issue.Kind = "blank_number"
		r.kind = rowBlank
	}
	r.problem = issue.Kind
	if r.Detail {
		issue.Value = string(dst)
		r.Issues = append(r.Issues, issue)
	}
	return dst
}

func (g *Generator) appendInvalid(dst []byte, kind int64, rnd *rng, r *Row) ([]byte, string) {
	// Start from a realistic number, then break it in a way no real number can match.
	seg := segment{lead: []byte("9"), width: 9, size: pow10(9)}
	if len(g.segs) > 0 {
		seg = g.segs[rnd.intn(int64(len(g.segs)))]
	}
	r.phone = appendPadded(append(r.phone[:0], seg.lead...), seg.lo+rnd.intn(seg.size), seg.width)
	n := r.phone
	style := g.Spec.Style
	switch kind % 6 {
	case 0:
		return append(append(dst, style...), n[:min(5, g.minTotal-1, len(n))]...), "too_short"
	case 1:
		dst = append(append(dst, style...), n...)
		for i := len(n); i < 20; i++ {
			dst = append(dst, byte('0'+rnd.intn(10)))
		}
		return dst, "too_long"
	case 2:
		for i := len(n) - 3; i < len(n); i++ {
			n[i] = byte('A' + rnd.intn(26))
		}
		return append(append(dst, style...), n...), "letters"
	case 3:
		n[len(n)-1-int(rnd.intn(3))] = "#*@!"[rnd.intn(4)]
		return append(append(dst, style...), n...), "symbols"
	case 4: // what Excel turns long numbers into
		dst = append(dst, n[0], '.')
		dst = append(dst, n[1:min(6, len(n))]...)
		return appendPadded(append(dst, "E+"...), int64(len(n)-1), 2), "scientific_notation"
	}
	for range n {
		dst = append(dst, '0')
	}
	return dst, "all_zeros"
}

const (
	emojiText   = " 😀🎉 नमस्ते"
	specialText = " \"quoted\", comma; <tag> & 'single'\nsecond line"
)

func (g *Generator) spoil(i, j int64, r *Row) {
	rnd := g.rng(i, 100)
	issue := Issue{Row: i + 1}
	col := 1
	var kinds []string
	if g.msgs != nil {
		kinds = []string{"blank_message", "missing_template_id", "unknown_template_id", "overlong_message", "emoji", "special_characters"}
	} else {
		kinds = []string{"missing_variable", "overlong_variable", "emoji", "special_characters"}
		col = 1 + int(rnd.intn(int64(len(g.cols))))
	}
	issue.Kind = kinds[j%int64(len(kinds))]
	r.content = issue.Kind
	stretch := func(b []byte, n int) []byte {
		if len(b) == 0 {
			b = append(b, 'x')
		}
		for unit := len(b); len(b) < n; {
			b = append(b, b[:unit]...)
		}
		return b
	}
	switch issue.Kind {
	case "blank_message", "missing_variable":
		r.Cells[col] = r.Cells[col][:0]
	case "missing_template_id":
		col = 2
		r.Cells[col] = r.Cells[col][:0]
	case "unknown_template_id":
		col = 2
		r.Cells[col] = append(r.Cells[col][:0], "UNKNOWN-"...)
		r.Cells[col] = appendPadded(r.Cells[col], rnd.intn(1e6), 6)
	case "overlong_message":
		r.Cells[col] = stretch(r.Cells[col], 2000)
	case "overlong_variable":
		r.Cells[col] = stretch(r.Cells[col], 500)
	case "emoji":
		r.Cells[col] = append(r.Cells[col], emojiText...)
	case "special_characters":
		r.Cells[col] = append(r.Cells[col], specialText...)
	}
	if r.Detail {
		issue.Column, issue.Value = g.headers[col], string(r.Cells[col])
		r.Issues = append(r.Issues, issue)
	}
}

// EachIssue calls fn for every deliberate problem in row order, without generating the other rows.
func (g *Generator) EachIssue(fn func(Issue) error) error {
	r := Row{Detail: true}
	for a, b := int64(0), int64(0); a < g.badRows.b || b < g.content.b; {
		pa, pb := int64(math.MaxInt64), int64(math.MaxInt64)
		if a < g.badRows.b {
			pa = g.badRows.pos(a) + g.badFrom
		}
		if b < g.content.b {
			pb = g.content.pos(b)
		}
		row := min(pa, pb)
		if pa == row {
			a++
		}
		if pb == row {
			b++
		}
		g.Row(row, &r)
		for _, is := range r.Issues {
			if err := fn(is); err != nil {
				return err
			}
		}
	}
	return nil
}
