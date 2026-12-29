package cron

import (
	"testing"
	"time"
)

func TestNext(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Skip(err)
	}
	for _, x := range []struct{ expr, from, want, text string }{
		{"*/5 * * * *", "2026-01-31 23:58", "2026-02-01 00:00", "every 5 minutes"},
		{"0 9 * * 1-5", "2026-01-30 09:00", "2026-02-02 09:00", "at 09:00 on Monday, Tuesday, Wednesday, Thursday, Friday"},
		{"30 2 * * *", "2026-03-28 03:00", "2026-03-30 02:30", "at 02:30"}, // 02:30 does not exist on 29 March
		{"0 0 29 2 *", "2026-01-01 00:00", "2028-02-29 00:00", "at 00:00 on day 29 of the month in February"},
		{"0 0 13 * fri", "2026-01-01 00:00", "2026-01-02 00:00", "at 00:00 on Friday or on day 13 of the month"},
		{"@weekly", "2026-01-01 00:00", "2026-01-04 00:00", "at 00:00 on Sunday"},
		{"0 0 * * 7", "2026-01-01 00:00", "2026-01-04 00:00", "at 00:00 on Sunday"},
		{"15 8,20 * jan,dec *", "2026-02-01 00:00", "2026-12-01 08:15", "at 08:15, 20:15 in January, December"},
	} {
		e, err := Parse(x.expr)
		if err != nil {
			t.Error(err)
			continue
		}
		from, _ := time.ParseInLocation("2006-01-02 15:04", x.from, berlin)
		if got := e.Next(from).Format("2006-01-02 15:04"); got != x.want {
			t.Errorf("%s after %s: %s, want %s", x.expr, x.from, got, x.want)
		}
		if e.Describe() != x.text {
			t.Errorf("%s: %q", x.expr, e.Describe())
		}
	}
	if e, _ := Parse("0 0 31 2 *"); !e.Next(time.Now()).IsZero() {
		t.Error("there is no 31 February")
	}
	for _, bad := range []string{"", "* * * *", "60 * * * *", "* * 0 * *", "5-1 * * * *", "*/0 * * * *", "x * * * *", "-1 * * * *"} {
		if _, err := Parse(bad); err == nil {
			t.Errorf("%q must not be valid", bad)
		}
	}
}
