// Package cron understands expressions with five fields: minute, hour, day of month, month, day of week.
package cron

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

type field struct {
	name     string
	min, max int
	names    []string
}

var (
	months = []string{"", "January", "February", "March", "April", "May", "June", "July", "August", "September", "October", "November", "December"}
	days   = []string{"Sunday", "Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday"}
	fields = []field{{"minute", 0, 59, nil}, {"hour", 0, 23, nil}, {"day of month", 1, 31, nil}, {"month", 1, 12, months}, {"day of week", 0, 7, days}}
	short  = map[string]string{"@yearly": "0 0 1 1 *", "@annually": "0 0 1 1 *", "@monthly": "0 0 1 * *", "@weekly": "0 0 * * 0", "@daily": "0 0 * * *", "@midnight": "0 0 * * *", "@hourly": "0 * * * *"}
)

type Expr struct {
	src  []string
	sets [5]uint64
}

func (f field) value(s string) (int, error) {
	if len(s) == 3 {
		for i, n := range f.names {
			if len(n) >= 3 && strings.EqualFold(n[:3], s) {
				return i, nil
			}
		}
	}
	n, err := strconv.Atoi(s)
	if err != nil || n < 0 {
		return 0, fmt.Errorf("invalid %s %q", f.name, s)
	}
	if n < f.min || n > f.max {
		return 0, fmt.Errorf("%s %d is not between %d and %d", f.name, n, f.min, f.max)
	}
	return n, nil
}

func Parse(s string) (*Expr, error) {
	s = strings.TrimSpace(s)
	if x := short[strings.ToLower(s)]; x != "" {
		s = x
	}
	e := &Expr{src: strings.Fields(s)}
	if len(e.src) != 5 {
		return nil, fmt.Errorf("a cron expression needs 5 fields: minute hour day-of-month month day-of-week")
	}
	for i, f := range fields {
		for part := range strings.SplitSeq(e.src[i], ",") {
			span, by, stepped := strings.Cut(part, "/")
			step := 1
			if stepped {
				var err error
				if step, err = strconv.Atoi(by); err != nil || step < 1 {
					return nil, fmt.Errorf("invalid step in %q", part)
				}
			}
			lo, hi := f.min, f.max
			if span != "*" {
				a, b, isRange := strings.Cut(span, "-")
				var err error
				if lo, err = f.value(a); err != nil {
					return nil, err
				}
				if isRange {
					if hi, err = f.value(b); err != nil {
						return nil, err
					}
					if lo > hi {
						return nil, fmt.Errorf("invalid range %q", span)
					}
				} else if !stepped {
					hi = lo
				}
			}
			for v := lo; v <= hi; v += step {
				e.sets[i] |= 1 << v
			}
		}
	}
	if e.sets[4]&(1<<7) != 0 { // 7 is Sunday too
		e.sets[4] |= 1
	}
	return e, nil
}

func (e *Expr) has(i, v int) bool { return e.sets[i]&(1<<v) != 0 }

func (e *Expr) day(t time.Time) bool {
	dom, dow := e.has(2, t.Day()), e.has(4, int(t.Weekday()))
	if e.src[2] != "*" && e.src[4] != "*" {
		return dom || dow // as every cron does when both are restricted
	}
	return dom && dow
}

// Next is the first matching time after t, or the zero time when there is none within five years.
func (e *Expr) Next(t time.Time) time.Time {
	limit := t.AddDate(5, 0, 0)
	t = t.Truncate(time.Minute).Add(time.Minute)
	// midnight does not exist on some days of clock changes; never go backwards
	midnight := func(y int, m time.Month, d int) time.Time {
		x := time.Date(y, m, d, 0, 0, 0, 0, t.Location())
		for !x.After(t) {
			x = x.Add(time.Hour)
		}
		return x
	}
	for t.Before(limit) {
		switch {
		case !e.has(3, int(t.Month())):
			t = midnight(t.Year(), t.Month()+1, 1)
		case !e.day(t):
			t = midnight(t.Year(), t.Month(), t.Day()+1)
		case !e.has(1, t.Hour()):
			t = t.Add(time.Hour - time.Duration(t.Minute())*time.Minute)
		case !e.has(0, t.Minute()):
			t = t.Add(time.Minute)
		default:
			return t
		}
	}
	return time.Time{}
}

func (e *Expr) values(i int, names []string) string {
	var out []string
	for v := range 60 {
		if !e.has(i, v) || i == 4 && v == 7 {
			continue
		}
		if names != nil {
			out = append(out, names[v])
		} else {
			out = append(out, strconv.Itoa(v))
		}
	}
	return strings.Join(out, ", ")
}

// Describe explains the expression in words.
func (e *Expr) Describe() string {
	number := func(s string) bool { _, err := strconv.Atoi(s); return err == nil }
	mi, ho := e.src[0], e.src[1]
	step := func(s string) (string, bool) { return strings.CutPrefix(s, "*/") }
	var out string
	everyMin, isMin := step(mi)
	everyHour, isHour := step(ho)
	switch {
	case mi == "*" && ho == "*":
		out = "every minute"
	case isMin && ho == "*":
		out = "every " + everyMin + " minutes"
	case number(mi) && ho == "*":
		out = "every hour at minute " + mi
	case number(mi) && isHour:
		out = "every " + everyHour + " hours at minute " + mi
	case number(mi) && !strings.ContainsAny(ho, "/-*"):
		m, _ := strconv.Atoi(mi)
		var at []string
		for h := range 24 {
			if e.has(1, h) {
				at = append(at, fmt.Sprintf("%02d:%02d", h, m))
			}
		}
		out = "at " + strings.Join(at, ", ")
	default:
		out = "at minute " + e.values(0, nil) + " past hour " + e.values(1, nil)
	}
	if e.src[4] != "*" {
		out += " on " + e.values(4, slices.Concat(days, []string{"Sunday"}))
	}
	if e.src[2] != "*" {
		if e.src[4] != "*" {
			out += " or"
		}
		out += " on day " + e.values(2, nil) + " of the month"
	}
	if e.src[3] != "*" {
		out += " in " + e.values(3, months)
	}
	return out
}
