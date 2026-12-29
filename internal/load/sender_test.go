package load

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"apistorm/internal/model"
)

type fake struct {
	n      atomic.Int64
	rows   atomic.Int64
	closed atomic.Bool
	report bool
}

func (*fake) Protocol() string { return "smpp" }
func (*fake) Target() TargetRequest {
	return TargetRequest{Name: "Message", Method: "SMPP", URL: "host:1"}
}
func (f *fake) Close()                     { f.closed.Store(true) }
func (f *fake) Len() int64                 { return 7 }
func (f *fake) Row(i int64) map[string]any { return map[string]any{"i": i} }

func (f *fake) Send(_ context.Context, n, _ int, data map[string]any, r *Reporter) bool {
	f.n.Add(1)
	f.rows.Add(data["i"].(int64))
	bad := n%10 == 0
	s := Sent{Code: "OK", Status: 200, Took: time.Millisecond, In: 10, Out: 20}
	if bad {
		s.Code, s.Status, s.Failed, s.Address = "THROTTLED", 429, true, "+49151"
	}
	r.Sent(s)
	if f.report {
		r.Expect("id", time.Now(), nil)
	}
	return !bad
}

type echo struct{ status string }

func (e echo) Track(_, _ string, _ time.Time, _ time.Duration, match func(Callback, time.Duration), _ func()) {
	match(Callback{Status: e.status}, time.Millisecond)
}
func (echo) Untrack(string) {}

func start(t *testing.T, f *fake, change func(*model.RunConfig), tr Tracker) (*Run, chan *Result) {
	t.Helper()
	c := model.DefaultRun()
	change(&c)
	r, err := New(Options{Config: c, Sender: f, Rows: f, Tracker: tr})
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *Result, 1)
	go func() { done <- r.Do(context.Background()) }()
	for r.Progress(false).StartedAt.IsZero() {
		time.Sleep(time.Millisecond)
	}
	return r, done
}

func TestSenderSendsAll(t *testing.T) {
	f := &fake{report: true}
	_, done := start(t, f, func(c *model.RunConfig) {
		c.TPS, c.DurationSec, c.MaxIterations, c.TrackCallbacks = 500, 0, 300, true
		c.Thresholds = []model.Threshold{{Metric: "deliveredRate", Op: ">=", Value: 99}}
	}, echo{"DELIVRD"})
	x := <-done
	if f.n.Load() != 300 || x.Summary.Count != 300 || x.Summary.Failed != 30 || x.Summary.Status["THROTTLED"] != 30 || x.Protocol != "smpp" || !f.closed.Load() || x.DataRows != 7 {
		t.Errorf("%d %+v", f.n.Load(), x.Summary)
	}
	if !x.Passed || *x.Thresholds[0].Actual != 100 || x.Callbacks.Received != 300 {
		t.Errorf("%+v %+v", x.Thresholds, x.Callbacks)
	}
	near(t, "seconds", x.ElapsedSec, 0.6, 0.3)
	if x.Samples[0].URL != "+49151" || x.Samples[0].Method != "SMPP" {
		t.Errorf("%+v", x.Samples[0])
	}
}

func TestPauseAndRate(t *testing.T) {
	for _, mode := range []string{"rate", "vus"} {
		f := &fake{}
		r, done := start(t, f, func(c *model.RunConfig) {
			c.Mode, c.TPS, c.RateLimit, c.VUs, c.DurationSec = mode, 100, 100, 3, 1.5
		}, nil)
		time.Sleep(500 * time.Millisecond)
		r.Pause()
		time.Sleep(20 * time.Millisecond)
		n := f.n.Load()
		time.Sleep(700 * time.Millisecond)
		if p := r.Progress(false); f.n.Load() > n+1 || !p.Live.Paused || p.Phase != "paused" {
			t.Errorf("%s: sent while paused: %d %d %+v", mode, n, f.n.Load(), p.Live)
		}
		r.SetRate(400)
		r.Resume()
		x := <-done
		near(t, mode+" messages", float64(x.Summary.Count), 50+400, 60)
		near(t, mode+" seconds", x.ElapsedSec, 2.2, 0.2)
		near(t, mode+" per second, without the pause", x.Summary.RPS, 300, 45)
		if x.Live.Paused || x.Status != "completed" {
			t.Errorf("%+v", x.Live)
		}
	}
	// lowering the rate of "send all" makes it longer, and stopping works while paused
	f := &fake{}
	r, done := start(t, f, func(c *model.RunConfig) { c.TPS, c.DurationSec, c.MaxIterations = 400, 0, 200 }, nil)
	time.Sleep(250 * time.Millisecond)
	r.SetRate(100)
	if x := <-done; x.Summary.Count != 200 || x.ElapsedSec < 1 {
		t.Error("lowered:", x.Summary.Count, x.ElapsedSec)
	}
	r, done = start(t, f, func(c *model.RunConfig) {}, nil)
	r.Pause()
	r.Stop()
	select {
	case x := <-done:
		if x.Status != "stopped" {
			t.Error(x.Status)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the paused test does not stop")
	}
}
