package load

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/model"
)

func host(t testing.TB, fn http.HandlerFunc) string {
	s := httptest.NewServer(fn)
	t.Cleanup(s.Close)
	return s.URL
}

func fast(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = io.WriteString(w, `{"id":"m1","status":"queued"}`)
}

func opts(t testing.TB, cfg string, reqs ...string) Options {
	t.Helper()
	o := Options{Config: model.DefaultRun()}
	if err := json.Unmarshal([]byte(cfg), &o.Config); err != nil {
		t.Fatal(err)
	}
	for _, r := range reqs {
		q := &model.Request{}
		if err := json.Unmarshal([]byte(r), q); err != nil {
			t.Fatal(err)
		}
		o.Requests = append(o.Requests, q)
	}
	return o
}

func do(t testing.TB, o Options) *Result {
	t.Helper()
	r, err := New(o)
	if err != nil {
		t.Fatal(err)
	}
	return r.Do(context.Background())
}

func near(t *testing.T, what string, got, want, tolerance float64) {
	t.Helper()
	if math.Abs(got-want) > tolerance {
		t.Errorf("%s: %v, want %v ± %v", what, got, want, tolerance)
	}
}

func TestHistogram(t *testing.T) {
	var h Histogram
	for i := 1; i <= 10000; i++ {
		h.Add(float64(i) / 10)
	}
	p := h.Percentiles(50, 95, 99)
	near(t, "p50", *p[0], 500, 6)
	near(t, "p95", *p[1], 950, 11)
	near(t, "p99", *p[2], 990, 11)
	s := h.Summary()
	if *s.Min != 0.1 || *s.Max != 1000 || s.Count != 10000 {
		t.Error(s)
	}
	n := 0.0
	d := h.Distribution(40)
	for _, x := range d {
		n += x[1]
	}
	if n != 10000 || len(d) > 41 {
		t.Error(n, len(d))
	}
	if (&Histogram{}).Summary().P50 != nil {
		t.Error("no data has no percentiles")
	}
	h.Add(1e12) // far outside
	h.Add(-1)
}

func TestPlan(t *testing.T) {
	c := model.DefaultRun()
	c.TPS, c.DurationSec, c.RampUpSec = 100, 10, 10
	p := ratePlan(c)
	near(t, "ramp", p.arrivals(10), 500, 1e-9)
	near(t, "all", p.arrivals(20), 1500, 1e-9)
	near(t, "rate", p.rate(5), 50, 1e-9)
	c.UseStages, c.StartTPS, c.Stages = true, 10, []model.Stage{{DurationSec: 10, TPS: 30}, {DurationSec: 5, TPS: 30}, {DurationSec: 0, TPS: 0}}
	near(t, "stages", ratePlan(c).arrivals(15), 350, 0.1)
}

func TestFixedRate(t *testing.T) {
	t.Parallel()
	var hits atomic.Int64
	u := host(t, func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1)%10 == 0 {
			w.WriteHeader(500)
		}
		fast(w, r)
	})
	r := do(t, opts(t, `{"tps":200,"durationSec":2,"thresholds":[{"metric":"p95","op":"<","value":1000},{"metric":"errorRate","op":"<","value":5},{"metric":"rps","op":">","value":100}]}`, `{"name":"Send","url":"`+u+`"}`))
	if r.Status != "completed" || r.Summary.Count != 400 || r.Live.Dropped != 0 || r.Summary.Failed != 40 || r.Summary.Status["500"] != 40 {
		t.Errorf("%s %d dropped %d failed %d %v", r.Status, r.Summary.Count, r.Live.Dropped, r.Summary.Failed, r.Summary.Status)
	}
	if len(r.Thresholds) != 3 || !r.Thresholds[0].Pass || r.Thresholds[1].Pass || !r.Thresholds[2].Pass || r.Passed || *r.Thresholds[1].Actual != 10 {
		t.Errorf("%+v", r.Thresholds)
	}
	if len(r.Samples) != 25 || r.Samples[0].Status != 500 || !strings.Contains(r.Samples[0].Body, "queued") {
		t.Errorf("%d samples", len(r.Samples))
	}
	near(t, "seconds", float64(len(r.Timeline)), 2, 1)
	near(t, "started in the first second", r.Timeline[0].Started, 200, 4)
	sum := 0.0
	for _, p := range r.Timeline {
		sum += p.Completed
	}
	if sum != 400 || *r.Timeline[0].Target != 200 || r.Timeline[0].P95 == nil {
		t.Error(sum)
	}
}

func TestSaturation(t *testing.T) {
	t.Parallel()
	u := host(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(100 * time.Millisecond); fast(w, r) })
	q := `{"name":"Slow","url":"` + u + `"}`
	var wg sync.WaitGroup
	wg.Go(func() { // 5 at a time, 10 per second each: 50 of 100 per second fit
		r := do(t, opts(t, `{"tps":100,"durationSec":1,"maxInFlight":5}`, q))
		if r.Live.Dropped < 40 || r.Live.Dropped+r.Summary.Count != 100 || r.Live.InFlightMax != 5 {
			t.Errorf("dropped %d, done %d, peak %d", r.Live.Dropped, r.Summary.Count, r.Live.InFlightMax)
		}
	})
	wg.Go(func() {
		r := do(t, opts(t, `{"tps":100,"durationSec":1,"maxInFlight":5,"saturation":"queue"}`, q))
		if r.Live.Dropped != 0 || r.Summary.Count != 100 {
			t.Errorf("queue: dropped %d, done %d", r.Live.Dropped, r.Summary.Count)
		}
	})
	wg.Go(func() {
		r := do(t, opts(t, `{"tps":100,"durationSec":5,"maxIterations":30}`, q))
		if r.Summary.Count != 30 || r.ElapsedSec > 2 {
			t.Errorf("limit: %d in %v s", r.Summary.Count, r.ElapsedSec)
		}
	})
	wg.Wait()
}

func TestUsers(t *testing.T) {
	t.Parallel()
	u := host(t, func(w http.ResponseWriter, r *http.Request) { time.Sleep(5 * time.Millisecond); fast(w, r) })
	q := `{"name":"Send","url":"` + u + `/{{to}}"}`
	var wg sync.WaitGroup
	wg.Go(func() {
		r := do(t, opts(t, `{"mode":"vus","vus":7,"durationSec":0,"iterations":103,"data":{"rows":[{"to":1}]}}`, q))
		if r.Summary.Count != 103 || !r.Passed || r.Live.InFlightMax != 7 {
			t.Errorf("exactly 103 were wanted: %d, peak %d, %s", r.Summary.Count, r.Live.InFlightMax, r.Status)
		}
	})
	wg.Go(func() {
		r := do(t, opts(t, `{"mode":"vus","vus":20,"durationSec":1,"rateLimit":50}`, q))
		near(t, "limited", float64(r.Summary.Count), 50, 3)
	})
	wg.Go(func() {
		r := do(t, opts(t, `{"mode":"vus","vus":2,"durationSec":1,"thinkTimeMs":60000}`, q))
		if r.Summary.Count != 2 || r.ElapsedSec > 1.5 {
			t.Errorf("think time must not delay the end: %d in %v s", r.Summary.Count, r.ElapsedSec)
		}
	})
	wg.Wait()
}

func TestStopResetAbort(t *testing.T) {
	t.Parallel()
	hang := host(t, func(_ http.ResponseWriter, r *http.Request) { <-r.Context().Done() })
	quick := host(t, fast)
	broken := host(t, func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(503) })
	var wg sync.WaitGroup
	for _, mode := range []string{`{"tps":50,"durationSec":30}`, `{"mode":"vus","vus":5,"durationSec":30}`} {
		wg.Go(func() {
			r, err := New(opts(t, mode, `{"name":"Hang","url":"`+hang+`"}`))
			if err != nil {
				t.Error(err)
				return
			}
			time.AfterFunc(300*time.Millisecond, r.Stop)
			time.AfterFunc(600*time.Millisecond, r.Stop)
			res := r.Do(context.Background())
			if res.Status != "stopped" || res.ElapsedSec > 1.5 || res.Summary.Failed != 0 || res.Live.InFlight != 0 || res.Passed {
				t.Errorf("%s: %s after %v s, %d failed, %d open", mode, res.Status, res.ElapsedSec, res.Summary.Failed, res.Live.InFlight)
			}
		})
	}
	wg.Go(func() {
		o := opts(t, `{"tps":100,"durationSec":3}`, `{"name":"Send","url":"`+quick+`"}`)
		var points atomic.Int64
		o.Emit = func(e string, v any) {
			if p, isProgress := v.(Progress); isProgress && e == "run-progress" {
				points.Add(int64(len(p.Timeline)))
			}
		}
		r, _ := New(o)
		time.AfterFunc(1500*time.Millisecond, r.Reset)
		res := r.Do(context.Background())
		near(t, "after the reset", float64(res.Summary.Count), 150, 12)
		near(t, "rate after the reset", res.Summary.RPS, 100, 8)
		if res.Timeline[0].T != 1 || *res.ResetAtSec < 1.4 || r.Totals()["200"] != 300 || points.Load() < 2 {
			t.Errorf("first second %d, totals %v, live points %d", res.Timeline[0].T, r.Totals(), points.Load())
		}
	})
	wg.Go(func() {
		res := do(t, opts(t, `{"tps":200,"durationSec":20,"abortOnErrorRatePct":50,"abortMinSamples":50}`, `{"name":"Send","url":"`+broken+`"}`))
		if res.Status != "aborted" || res.ElapsedSec > 3 || !strings.Contains(res.Reason, "100.0%") {
			t.Errorf("%s %s", res.Status, res.Reason)
		}
	})
	wg.Go(func() { // the server closes
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		r, _ := New(opts(t, `{"mode":"vus","vus":5,"durationSec":30}`, `{"name":"Hang","url":"`+hang+`"}`))
		if res := r.Do(ctx); res.Status != "aborted" || res.ElapsedSec > 1 {
			t.Errorf("%s after %v s", res.Status, res.ElapsedSec)
		}
	})
	wg.Wait()
	r, _ := New(opts(t, `{}`, `{"url":"`+quick+`"}`))
	r.Stop() // before the start
	if res := r.Do(context.Background()); res.Summary.Count != 0 || res.Passed {
		t.Error("nothing may be sent after a stop")
	}
}

func TestFlowScriptsAndVariables(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	seen := map[string]int{}
	u := host(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		seen[r.URL.Path+r.Header.Get("X-Token")]++
		mu.Unlock()
		fast(w, r)
	})
	o := opts(t, `{"mode":"vus","vus":8,"durationSec":0,"iterations":200}`,
		`{"name":"Login","url":"`+u+`/login","extract":[{"var":"id","from":"json","path":"$.id"}],"scripts":{"post":"pm.environment.set('token','t'+pm.info.iteration%1); pm.environment.set('own'+pm.info.iteration, 1)"}}`,
		`{"name":"Send","url":"`+u+`/send/{{id}}","headers":[{"key":"X-Token","value":"{{token}}"}],"scripts":{"post":"pm.execution.setNextRequest(null)"}}`,
		`{"name":"Never","url":"`+u+`/never"}`)
	r := do(t, o)
	if r.Iterations() != 200 || seen["/login"] != 200 || seen["/send/m1t0"] != 200 || len(seen) != 2 {
		t.Errorf("%v", seen)
	}
	if len(r.PerRequest) != 3 || r.PerRequest[1].Count != 200 || r.PerRequest[2].Count != 0 || r.Target.Requests[0].Name != "Login" {
		t.Error("numbers per request")
	}
}

func (r *Result) Iterations() int64 { return r.Live.Iterations.Completed }

type fakeTracker struct {
	mu sync.Mutex
	m  map[string]func()
}

func (f *fakeTracker) Track(id, _ string, sentAt time.Time, _ time.Duration, match func(Callback, time.Duration), missed func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.m[id] = missed
	if len(f.m)%2 == 0 {
		delete(f.m, id)
		time.AfterFunc(20*time.Millisecond, func() { match(Callback{Status: "DELIVRD", Path: "/cb"}, time.Since(sentAt)) })
	}
}

func (f *fakeTracker) Untrack(string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, fn := range f.m {
		fn()
	}
	clear(f.m)
}

func TestCallbacksAndAllowedHosts(t *testing.T) {
	t.Parallel()
	var n atomic.Int64
	u := host(t, func(w http.ResponseWriter, _ *http.Request) { fmt.Fprintf(w, `{"id":"m%d"}`, n.Add(1)) })
	o := opts(t, `{"mode":"vus","vus":4,"durationSec":0,"iterations":20,"trackCallbacks":true,"callbackTimeoutMs":300,"thresholds":[{"metric":"cbTimeoutRate","op":"<","value":1}]}`,
		`{"name":"Send","url":"`+u+`","callback":{"correlateBy":"response","from":"json","path":"$.id"}}`)
	o.Tracker = &fakeTracker{m: map[string]func(){}}
	r := do(t, o)
	if c := r.Callbacks; c.Tracked != 20 || c.Received+c.Timeouts != 20 || c.Received == 0 || c.Pending != 0 || c.Statuses["DELIVRD"] != c.Received || *c.Latency.P50 < 15 {
		t.Errorf("%+v", c)
	}
	if r.ElapsedSec < 0.3 || r.Summary.RPS < 2*20/r.ElapsedSec {
		t.Errorf("waiting for callbacks lowers the throughput: %v/s in %v s", r.Summary.RPS, r.ElapsedSec)
	}
	if r.Passed || *r.Thresholds[0].Actual == 0 {
		t.Errorf("%+v", r.Thresholds)
	}
	before := n.Load()
	o = opts(t, `{"mode":"vus","vus":1,"durationSec":0,"iterations":2}`, `{"name":"Send","url":"`+u+`"}`)
	o.Allow = func(h string) error { return errors.New(h + " is not allowed") }
	if r := do(t, o); r.Summary.NetErrors != 2 || n.Load() != before {
		t.Errorf("%+v", r.Summary)
	}
}

func TestLongTimelineStaysSmall(t *testing.T) {
	r, _ := New(opts(t, `{"mode":"vus","vus":1}`, `{"url":"http://x"}`))
	r.startedAt = time.Now().Add(-5 * time.Hour)
	for i := range 5 * 3600 {
		s := newSecond(i)
		s.Completed = 10
		s.latency(float64(i%7) + 1)
		r.seconds[i] = s
	}
	r.mu.Lock()
	r.finalize(false)
	r.mu.Unlock()
	p := r.Progress(true)
	if len(p.Timeline) > maxPoints || p.Step < 4 || p.Timeline[5].Completed != 10 || *p.Timeline[5].Max != 7 || p.Timeline[5].T != 5*p.Step || len(r.seconds) > 1 {
		t.Errorf("%d points of %d s, %+v", len(p.Timeline), p.Step, p.Timeline[5])
	}
}

func TestSettingsAreChecked(t *testing.T) {
	for _, bad := range []string{`{"tps":0}`, `{"tps":-1}`, `{"mode":"x"}`, `{"mode":"vus","vus":0}`, `{"mode":"vus","vus":1,"durationSec":0}`, `{"thresholds":[{"metric":"foo","op":"<","value":1}]}`, `{"thresholds":[{"metric":"p95","op":"=","value":1}]}`} {
		if _, err := New(opts(t, bad, `{"url":"http://x"}`)); err == nil {
			t.Error(bad)
		}
	}
	if _, err := New(opts(t, `{}`, `{"protocol":"ws","url":"ws://x"}`)); err == nil {
		t.Error("only HTTP")
	}
}

func BenchmarkUsers(b *testing.B) {
	u := host(b, fast)
	for _, x := range []struct{ name, extra string }{{"plain", ""}, {"check+extract", `,"assertions":[{"type":"status","op":"eq","value":"200"}],"extract":[{"var":"id","from":"json","path":"$.id"}]`}, {"script", `,"scripts":{"post":"pm.test('ok', () => pm.response.to.have.status(200))"}`}} {
		b.Run(x.name, func(b *testing.B) {
			o := opts(b, `{"mode":"vus","vus":50,"durationSec":0}`, `{"name":"Send","method":"POST","url":"`+u+`/sms","body":{"mode":"json","raw":"{\"ref\":\"{{$uuid}}\"}"}`+x.extra+`}`)
			o.Config.Iterations = int64(b.N)
			b.ResetTimer()
			r := do(b, o)
			b.ReportMetric(r.Summary.RPS, "req/s")
			if r.Summary.Failed > 0 {
				b.Fatal(r.Summary.Errors, r.Samples[0])
			}
		})
	}
	_ = engine.Version
}
