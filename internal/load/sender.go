package load

import (
	"context"
	"time"

	"apistorm/internal/engine"
)

// Sender sends something other than HTTP requests, for example messages over SMPP.
type Sender interface {
	Protocol() string
	Target() TargetRequest
	// Send does one iteration and reports false when it failed.
	Send(ctx context.Context, n, vu int, data map[string]any, r *Reporter) bool
	Close()
}

// Sent is the result of one message. Status uses the classes of HTTP, so that charts work for all protocols.
type Sent struct {
	Code    string // shown in the table, for example ESME_ROK
	Status  int
	Err     string // no answer
	Took    time.Duration
	In, Out int
	Failed  bool
	Address string // for samples
	Body    string
}

// Reporter takes the results of a Sender.
type Reporter struct{ r *Run }

func (x *Reporter) Sent(s Sent) {
	res := &engine.Response{Status: s.Status, Err: s.Err, BytesIn: int64(s.In), BytesOut: int64(s.Out), Body: []byte(s.Body)}
	res.Timings.Total = float64(s.Took.Microseconds()) / 1000
	x.r.recordAs(s.Code, 0, &engine.Result{Prepared: &engine.Prepared{Method: x.r.o.Requests[0].Method, URL: s.Address}}, res, s.Failed)
}

// Expect waits for the report about a message, if the run tracks them.
func (x *Reporter) Expect(id string, sentAt time.Time, done func(Callback, time.Duration, bool)) {
	r := x.r
	if !r.cfg.TrackCallbacks || r.o.Tracker == nil {
		if done != nil {
			done(Callback{}, 0, false)
		}
		return
	}
	if id == "" {
		r.mu.Lock()
		r.cb.NoID++
		r.mu.Unlock()
		if done != nil {
			done(Callback{}, 0, false)
		}
		return
	}
	r.expect(id, r.o.Requests[0].Name, sentAt, done)
}

// Source produces the data of the iterations, when they are too many for a list.
type Source interface {
	Len() int64
	Row(i int64) map[string]any
}

/* ---------------------------------------------------------- changes on the way */

// Pause stops starting new iterations until Resume. The plan continues where it was.
func (r *Run) Pause() {
	r.mu.Lock()
	if r.pausedAt.IsZero() && r.status == "running" && r.phase == "running" {
		r.pausedAt, r.phase = time.Now(), "paused"
		r.paused.Store(true)
	}
	r.mu.Unlock()
	r.o.Emit("run-progress", r.Progress(false))
}

func (r *Run) Resume() {
	r.unpause()
	r.o.Emit("run-progress", r.Progress(false))
}

func (r *Run) unpause() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.pausedAt.IsZero() {
		return
	}
	r.pausedFor += time.Since(r.pausedAt)
	r.pausedAt = time.Time{}
	if r.phase == "paused" {
		r.phase = "running"
	}
	r.paused.Store(false)
}

// SetRate changes the rate of a running test. It replaces the rest of the ramp or the stages; the end stays the same.
func (r *Run) SetRate(tps float64) {
	r.mu.Lock()
	if r.cfg.Mode == "rate" {
		t := r.planTime()
		r.planned += r.plan.arrivals(t)
		left := max(r.plan.seconds()-t, 0.001)
		r.planFrom += t
		r.plan = plan{start: tps, stages: ratePlan(changed(tps, left)).stages}
	} else {
		r.cfg.RateLimit = tps
	}
	r.mu.Unlock()
	r.o.Emit("run-progress", r.Progress(false))
}

// pauses is the time spent paused so far. The caller holds the lock.
func (r *Run) pauses() time.Duration {
	if !r.pausedAt.IsZero() {
		return r.pausedFor + time.Since(r.pausedAt)
	}
	return r.pausedFor
}

// planTime is the time since the start of the present plan without pauses. The caller holds the lock.
func (r *Run) planTime() float64 {
	return max(0, (time.Since(r.startedAt)-r.pauses()).Seconds()-r.planFrom)
}

// waitPaused waits while the test is paused and reports false when it was stopped.
func (r *Run) waitPaused() bool {
	for r.paused.Load() {
		if !r.pause(20 * time.Millisecond) {
			return false
		}
	}
	return !r.ending()
}
