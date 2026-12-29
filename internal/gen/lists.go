package gen

import (
	"fmt"
	"sort"
)

// List asks for a file of numbers the campaign must not reach, such as an opt-out list.
type List struct {
	Percent float64 `json:"percent,omitempty"` // share of the campaign's valid numbers to list
	Extra   int64   `json:"extra,omitempty"`   // listed numbers that are not in the campaign
}

const (
	OptOut    = "opt_out"
	Blacklist = "blacklist"
)

type ListInfo struct {
	Kind          string `json:"kind"`
	InCampaign    int64  `json:"in_campaign"`
	NotInCampaign int64  `json:"not_in_campaign"`

	offset int64 // where its numbers start among the picked and the spare ones
	spare  int64
	order  perm
}

func (l *ListInfo) Rows() int64 { return l.InCampaign + l.NotInCampaign }

// spare is a segment's numbers that the campaign does not use.
type spare struct {
	segment
	begin int64 // rank of its first spare number
}

func (g *Generator) buildLists(groups [][]*segment) error {
	s := g.Spec
	var picked, extra int64
	for i, in := range []List{s.OptOut, s.Blacklist} {
		if in == (List{}) {
			continue
		}
		if in.Percent > 0 && g.valid == 0 {
			return fmt.Errorf("opt-out and blacklist files need at least one valid number in the campaign")
		}
		l := ListInfo{Kind: []string{OptOut, Blacklist}[i], InCampaign: portion(g.valid, in.Percent), NotInCampaign: in.Extra, offset: picked, spare: extra}
		l.order = newPerm(l.Rows(), g.key(6+uint64(i)))
		picked += l.InCampaign
		extra += in.Extra
		g.lists = append(g.lists, l)
	}
	if picked > g.valid {
		return fmt.Errorf("the campaign has only %d valid numbers, but the opt-out and blacklist files need %d different ones", g.valid, picked)
	}
	g.pick = newPerm(g.valid, g.key(5))
	if extra == 0 {
		return nil
	}
	var all []*segment
	var weights []float64
	var limits []int64
	var left int64
	for _, segs := range groups {
		for _, seg := range segs {
			all = append(all, seg)
			weights = append(weights, 1)
			limits = append(limits, seg.free()-seg.n)
			left += seg.free() - seg.n
		}
	}
	if extra > left {
		return fmt.Errorf("the opt-out and blacklist files need %d numbers from outside the campaign, but only %d are left with these settings", extra, left)
	}
	var begin int64
	for i, n := range share(extra, weights, limits) {
		if n > 0 {
			g.spares = append(g.spares, spare{*all[i], begin})
			begin += n
		}
	}
	return nil
}

// Lists describes the opt-out and blacklist files. A number is never in both.
func (g *Generator) Lists() []ListInfo { return g.lists }

// listOf returns 1 + the index of the list holding a valid number, or 0.
func (g *Generator) listOf(rank int64) int {
	if len(g.lists) == 0 {
		return 0
	}
	p := g.pick.indexOf(rank)
	for i := range g.lists {
		if l := &g.lists[i]; p >= l.offset && p < l.offset+l.InCampaign {
			return i + 1
		}
	}
	return 0
}

// ListRow fills r with row i of a list: one phone number, written like those in the campaign.
func (g *Generator) ListRow(list int, i int64, r *Row) {
	l := &g.lists[list]
	dst := append(r.cell(0), g.Spec.Style...)
	if k := l.order.at(i); k < l.InCampaign {
		dst, _ = g.appendValid(dst, g.pick.at(l.offset+k))
	} else {
		k += l.spare - l.InCampaign
		sp := &g.spares[sort.Search(len(g.spares), func(i int) bool { return g.spares[i].begin > k })-1]
		dst = sp.appendNumber(dst, sp.n+k-sp.begin)
	}
	r.Cells[0] = dst
	r.Cells = r.Cells[:1]
}
