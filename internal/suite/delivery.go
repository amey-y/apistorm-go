package suite

import (
	"context"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/sms"
)

// Delivery follows a message after the API accepted it: to a simulated message centre and back as a callback.
type Delivery struct {
	Report    bool   `json:"report"` // wait for the callback with the delivery report
	TimeoutMs int    `json:"timeoutMs"`
	Expect    string `json:"expect"`   // statuses that are right, separated by commas; empty accepts all
	Ignore    string `json:"ignore"`   // statuses on the way, after which another callback follows
	Compare   bool   `json:"compare"`  // every target must have the same outcome as the baseline
	CentreID  string `json:"centreId"` // simulated message centre that must get the message; empty does not check
	Number    string `json:"number"`   // where these are in the body of the request
	Text      string `json:"text"`
	Sender    string `json:"sender"`
}

func DefaultDelivery() Delivery {
	return Delivery{TimeoutMs: 30_000, Compare: true, Ignore: "ACCEPTED, ACCEPTD, QUEUED, SUBMITTED, SENT, ENROUTE, PENDING", Number: "to", Text: "text", Sender: "from"}
}

func (d *Delivery) On() bool { return d.Report || d.CentreID != "" }

// Arrival is a message that reached the simulated message centre.
type Arrival struct {
	At       time.Time `json:"at"`
	SystemID string    `json:"systemId"`
	From     string    `json:"from"`
	To       string    `json:"to"`
	Text     string    `json:"text"`
	Encoding string    `json:"encoding"`
	Parts    int       `json:"parts"`
	Missing  int       `json:"missing,omitempty"`
	Status   string    `json:"status"`
	State    string    `json:"state"` // of the delivery report the centre sent
	TookMs   float64   `json:"tookMs"`
}

// Report is the callback with the outcome.
type Report struct {
	Status string  `json:"status"`
	TookMs float64 `json:"tookMs"`
	Path   string  `json:"path,omitempty"`
	Body   string  `json:"body,omitempty"`
}

// Delivered is what became of the message of one cell.
type Delivered struct {
	Report   *Report  `json:"report,omitempty"`
	Arrival  *Arrival `json:"arrival,omitempty"`
	Problems []string `json:"problems,omitempty"`
}

func (d *Delivered) problem(f string, a ...any) {
	d.Problems = append(d.Problems, fmt.Sprintf(f, a...))
}

func listed(list, v string) bool {
	return slices.ContainsFunc(strings.Split(list, ","), func(x string) bool { return strings.EqualFold(strings.TrimSpace(x), v) })
}

// watch waits for the report about one request.
type watch struct {
	p      *Plan
	sentAt time.Time
	id     string
	got    chan *Report // nil when it did not come in time
}

func (p *Plan) follows(phase string) bool { return p.Delivery.On() && phase == "test" }

func (w *watch) expect(id string, sentAt time.Time) {
	if w.id != "" || id == "" {
		return
	}
	w.id, w.sentAt = id, sentAt
	d := &w.p.Delivery
	end := sentAt.Add(time.Duration(d.TimeoutMs) * time.Millisecond)
	var track func()
	track = func() {
		w.p.Tracker.Track(id, "", sentAt, max(time.Until(end), time.Millisecond), func(c load.Callback, took time.Duration) {
			if c.Status != "" && listed(d.Ignore, c.Status) && time.Now().Before(end) {
				track()
				return
			}
			w.got <- &Report{Status: c.Status, TookMs: float64(took.Microseconds()) / 1000, Path: c.Path, Body: clip([]byte(c.Body), 16<<10)}
		}, func() { w.got <- nil })
	}
	track()
}

// field reads a value of the body that was sent, which is JSON or a form.
func field(q *engine.Prepared, path string) string {
	if path == "" || q == nil {
		return ""
	}
	if v, err := ojson.Parse(q.Body); err == nil {
		x, _ := ojson.Lookup(v, path)
		if l, isList := x.([]any); isList && len(l) > 0 {
			x = l[0]
		}
		if x == nil {
			return ""
		}
		return ojson.String(x)
	}
	if f, err := url.ParseQuery(string(q.Body)); err == nil && f.Has(path) {
		return f.Get(path)
	}
	if u, err := url.Parse(q.URL); err == nil {
		return u.Query().Get(path)
	}
	return ""
}

func (p *Plan) follow(ctx context.Context, t *Target, r *model.Request, c *Cell, q *engine.Prepared, w *watch) {
	d := &p.Delivery
	if c.Error != "" || c.Status == 0 || c.Status >= 400 {
		return // nothing was accepted
	}
	number := field(q, d.Number)
	out := &Delivered{}
	from := w.sentAt
	if from.IsZero() {
		from = c.sentAt
	}
	if d.CentreID != "" && number != "" && r.Method != "GET" && p.Arrived != nil {
		text, sender := field(q, d.Text), field(q, d.Sender)
		c.Delivery = out
		limit, cancel := context.WithDeadline(ctx, from.Add(time.Duration(d.TimeoutMs)*time.Millisecond))
		a := p.Arrived(limit, from, t.SystemID, number, text)
		cancel()
		if out.Arrival = a; a == nil {
			out.problem("the message to %s did not reach the message centre within %g s", number, float64(d.TimeoutMs)/1000)
		} else {
			out.compareSent(a, text, sender)
		}
	}
	if d.Report && w.id != "" {
		c.Delivery = out
		select {
		case <-ctx.Done():
			return
		case out.Report = <-w.got:
		}
		switch x := out.Report; {
		case x == nil:
			out.problem("no delivery report within %g s", float64(d.TimeoutMs)/1000)
		case d.Expect != "" && !listed(d.Expect, x.Status):
			out.problem("the delivery report says %q, expected %s", x.Status, d.Expect)
		case out.Arrival != nil && out.Arrival.State != "" && x.Status != "" && load.Delivered(out.Arrival.State) != load.Delivered(x.Status):
			out.problem("the message centre reported %s, but the callback says %s", out.Arrival.State, x.Status)
		}
	}
}

func (d *Delivered) compareSent(a *Arrival, text, sender string) {
	if a.Missing > 0 {
		d.problem("%d of %d parts are missing", a.Missing, a.Parts)
	}
	if text != "" {
		if a.Text != text {
			d.problem("the message centre got the text %q instead of %q", short(a.Text), short(text))
		}
		m := sms.Measure(text)
		if a.Parts != m.Segments {
			d.problem("sent in %d parts instead of %d", a.Parts, m.Segments)
		}
		if a.Encoding != m.Encoding && a.Encoding != "ASCII" && a.Encoding != "Latin-1" {
			d.problem("sent as %s instead of %s", a.Encoding, m.Encoding)
		}
	}
	if sender != "" && a.From != sender && a.From != strings.TrimPrefix(sender, "+") {
		d.problem("the sender is %q instead of %q", a.From, sender)
	}
}

func short(s string) string {
	if r := []rune(s); len(r) > 60 {
		return string(r[:60]) + "…"
	}
	return s
}

// compareWith finds different outcomes on two targets.
func (d *Delivered) compareWith(base *Delivered) {
	switch {
	case base == nil || d == nil:
		return
	case base.Report != nil && d.Report != nil && base.Report.Status != d.Report.Status:
		d.problem("the delivery report says %q, on the baseline %q", d.Report.Status, base.Report.Status)
	}
	if a, b := d.Arrival, base.Arrival; a != nil && b != nil {
		if a.Text != b.Text {
			d.problem("the text at the message centre differs from the baseline")
		}
		if a.Parts != b.Parts || a.Encoding != b.Encoding {
			d.problem("sent as %d × %s, on the baseline as %d × %s", a.Parts, a.Encoding, b.Parts, b.Encoding)
		}
		if a.From != b.From {
			d.problem("the sender is %q, on the baseline %q", a.From, b.From)
		}
	}
}

// Slim leaves out contents, for the live view.
func (d *Delivered) Slim() *Delivered {
	if d == nil {
		return nil
	}
	x := &Delivered{}
	if d.Report != nil {
		x.Report = &Report{Status: d.Report.Status, TookMs: d.Report.TookMs}
	}
	if a := d.Arrival; a != nil {
		x.Arrival = &Arrival{At: a.At, Encoding: a.Encoding, Parts: a.Parts, State: a.State, TookMs: a.TookMs}
	}
	return x
}

func (d *Delivered) texts() []string {
	if d == nil {
		return nil
	}
	return d.Problems
}
