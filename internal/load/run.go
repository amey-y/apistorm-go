package load

import (
	"context"
	"fmt"
	"maps"
	"math"
	"math/rand/v2"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

// Callback is a received callback that belongs to a request.
type Callback struct {
	Method, Path, Body string
	Status             string // from the field configured for the bin, for example the delivery status
	Error              string // error code of a delivery report
}

// Tracker waits for callbacks. Exactly one of the functions is called for every Track.
type Tracker interface {
	Track(id, run string, sentAt time.Time, timeout time.Duration, match func(Callback, time.Duration), missed func())
	Untrack(run string)
}

type Options struct {
	ID, By, Source string
	Config         model.RunConfig
	Requests       []*model.Request
	Collection     *model.Collection
	Environment    *model.Environment
	Globals        []model.KV
	Target         string // name of the host or version, when one was chosen
	CallbackBase   func(string) string
	Tracker        Tracker
	Tokens         *engine.Tokens
	ScriptTimeout  time.Duration
	Allow          func(host string) error // refuses hosts that must not get load
	Emit           func(event string, v any)
	Sender         Sender // instead of Requests
	Rows           Source // instead of the rows in Config
}

type Counts struct {
	Started   int64 `json:"started"`
	Completed int64 `json:"completed"`
	Failed    int64 `json:"failed"`
}

type Live struct {
	Paused      bool     `json:"paused"`
	InFlight    int      `json:"inFlight"`
	InFlightMax int      `json:"inFlightMax"`
	Scheduled   int64    `json:"scheduled"`
	Dropped     int64    `json:"dropped"`
	Backlog     int64    `json:"backlog"`
	Iterations  Counts   `json:"iterations"`
	CurrentRPS  float64  `json:"currentRps"`
	TargetRPS   *float64 `json:"targetRps"`
}

type Callbacks struct {
	Tracked  int64            `json:"tracked"`
	Received int64            `json:"received"`
	Timeouts int64            `json:"timeouts"`
	Pending  int64            `json:"pending"`
	NoID     int64            `json:"noId"`
	Latency  Latency          `json:"latency"`
	Statuses map[string]int64 `json:"statuses"`
}

type Sample struct {
	At           time.Time      `json:"at"`
	T            float64        `json:"t"`
	Request      string         `json:"request"`
	Method       string         `json:"method"`
	URL          string         `json:"url"`
	Status       int            `json:"status"`
	Error        string         `json:"error,omitempty"`
	TimeMs       float64        `json:"timeMs"`
	FailedChecks []engine.Check `json:"failedChecks,omitempty"`
	Body         string         `json:"body,omitempty"`
}

type CallbackSample struct {
	Request   string  `json:"request"`
	RequestID string  `json:"requestId"`
	LatencyMs float64 `json:"latencyMs"`
	Method    string  `json:"method"`
	Path      string  `json:"path"`
	Status    string  `json:"status,omitempty"`
	Body      string  `json:"body,omitempty"`
}

// Progress is what the page gets every second.
type Progress struct {
	ID           string       `json:"id"`
	Name         string       `json:"name"`
	By           string       `json:"by,omitempty"`
	Source       string       `json:"source,omitempty"`
	TargetName   string       `json:"targetName,omitempty"`
	Mode         string       `json:"mode"`
	Protocol     string       `json:"protocol"` // http or smpp
	Status       string       `json:"status"`   // running, stopping, completed, stopped, aborted or failed
	Phase        string       `json:"phase"`
	Reason       string       `json:"reason"`
	StartedAt    time.Time    `json:"startedAt"`
	EndedAt      *time.Time   `json:"endedAt"`
	ElapsedSec   float64      `json:"elapsedSec"`
	PlannedSec   float64      `json:"plannedSec"`
	Live         Live         `json:"live"`
	Summary      *Metrics     `json:"summary"`
	PerRequest   []*Metrics   `json:"perRequest"`
	Distribution [][2]float64 `json:"distribution"`
	HeatEdges    []float64    `json:"heatEdges"`
	ResetAtSec   *float64     `json:"resetAtSec"`
	Callbacks    Callbacks    `json:"callbacks"`
	Step         int          `json:"step"` // seconds per point of the timeline
	Timeline     []Point      `json:"timeline"`
}

type Verdict struct {
	model.Threshold
	Actual *float64 `json:"actual"`
	Pass   bool     `json:"pass"`
}

type TargetRequest struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Method string `json:"method"`
	URL    string `json:"url"`
}

type Target struct {
	Requests    []TargetRequest `json:"requests"`
	Collection  string          `json:"collection,omitempty"`
	Environment string          `json:"environment,omitempty"`
}

type Result struct {
	Progress
	Config          model.RunConfig  `json:"config"`
	DataRows        int              `json:"dataRows"`
	Target          Target           `json:"target"`
	Thresholds      []Verdict        `json:"thresholds"`
	Passed          bool             `json:"passed"`
	Samples         []Sample         `json:"samples"`
	CallbackSamples []CallbackSample `json:"callbackSamples"`
}

const maxPoints = 3600

type Run struct {
	o    Options
	cfg  model.RunConfig
	plan plan
	pool *engine.Pool

	soft     chan struct{} // closed: start nothing new
	softOnce sync.Once
	ctx      context.Context // cancelled: end what is running
	hard     context.CancelFunc
	wg       sync.WaitGroup

	inFlight  atomic.Int64
	started   atomic.Int64
	scheduled atomic.Int64
	sampling  atomic.Bool // failed requests are still wanted as samples
	callbacks atomic.Int64
	paused    atomic.Bool

	scripts bool
	varsMu  sync.Mutex // for vars: scripts change them for later iterations of this run
	vars    *engine.Scopes
	boxes   chan *engine.Sandbox // kept for the whole run: creating one is slow, and a sync.Pool would lose them
	checked []bool               // request i has an own check of the status

	mu           sync.Mutex // for everything below
	status       string
	phase        string
	reason       string
	startedAt    time.Time
	endedAt      time.Time
	answeredAt   time.Time // all requests are done; callbacks may still be missing
	statsFrom    time.Time
	total        *Metrics
	per          []*Metrics
	iterations   Counts
	dropped      int64
	backlog      int64
	peak         int
	seconds      map[int]*second
	timeline     []Point
	step         int
	sent         int // the page has the points up to this second
	from         int // first second after a reset
	resetAt      *float64
	samples      []Sample
	cb           Callbacks
	cbHist       Histogram
	cbSamples    []CallbackSample
	stopped      bool
	pausedBefore time.Duration    // pauses before the last reset
	totals       map[string]int64 // status -> count, never reset: for Prometheus
	pausedAt     time.Time
	pausedFor    time.Duration
	planFrom     float64 // seconds before the present plan
	planned      float64 // iterations of the earlier plans
	toEnd        bool    // go on until all iterations are done, however long it takes
}

/* ------------------------------------------------------------------- plan */

type plan struct {
	start  float64
	stages []model.Stage
}

func ratePlan(c model.RunConfig) plan {
	var p plan
	if c.UseStages && len(c.Stages) > 0 {
		p.start = c.StartTPS
		p.stages = slices.Clone(c.Stages)
	} else {
		p.start = c.TPS
		if c.RampUpSec > 0 {
			p.start = c.StartTPS
			p.stages = append(p.stages, model.Stage{DurationSec: c.RampUpSec, TPS: c.TPS})
		}
		p.stages = append(p.stages, model.Stage{DurationSec: c.DurationSec, TPS: c.TPS})
	}
	for i := range p.stages {
		p.stages[i].DurationSec, p.stages[i].TPS = max(0.001, p.stages[i].DurationSec), max(0, p.stages[i].TPS)
	}
	return p
}

// changed is the rest of a plan after the rate was changed by hand.
func changed(tps, seconds float64) model.RunConfig {
	return model.RunConfig{TPS: tps, DurationSec: seconds}
}

func (p plan) seconds() (s float64) {
	for _, x := range p.stages {
		s += x.DurationSec
	}
	return s
}

// arrivals is the number of iterations that should have started after t seconds.
func (p plan) arrivals(t float64) float64 {
	acc, r := 0.0, p.start
	for _, s := range p.stages {
		if t <= s.DurationSec {
			return acc + r*t + (s.TPS-r)*t*t/(2*s.DurationSec)
		}
		acc += (r + s.TPS) / 2 * s.DurationSec
		t, r = t-s.DurationSec, s.TPS
	}
	return acc
}

func (p plan) rate(t float64) float64 {
	r := p.start
	for _, s := range p.stages {
		if t <= s.DurationSec {
			return r + (s.TPS-r)*t/s.DurationSec
		}
		t, r = t-s.DurationSec, s.TPS
	}
	return r
}

/* ------------------------------------------------------------------ start */

func check(c *model.RunConfig) error {
	bad := func(f string, a ...any) error { return model.Errf(400, f, a...) }
	for _, f := range []float64{c.TPS, c.StartTPS, c.DurationSec, c.RampUpSec, c.RateLimit, c.GracefulStopSec, c.AbortOnErrorRatePct, float64(c.Iterations), float64(c.MaxIterations), float64(c.ThinkTimeMs), float64(c.ThinkJitterMs)} {
		if f < 0 || math.IsNaN(f) || math.IsInf(f, 0) {
			return bad("Load test settings must not be negative")
		}
	}
	switch c.Mode {
	case "rate":
		if c.MaxInFlight <= 0 {
			c.MaxInFlight = 200
		}
		if c.MaxInFlight > 100_000 {
			return bad("At most 100000 iterations can be in flight")
		}
		if c.Saturation != "queue" {
			c.Saturation = "drop"
		}
		if c.DurationSec == 0 && c.MaxIterations > 0 && !c.UseStages && c.TPS > 0 { // send all, however long it takes
			c.DurationSec = max(0, float64(c.MaxIterations)-(c.StartTPS+c.TPS)/2*c.RampUpSec)/c.TPS + 0.01
			c.UntilDone = true
		}
		p := ratePlan(*c)
		if p.arrivals(p.seconds()) < 1 {
			return bad("With this rate and duration nothing would be sent")
		}
	case "vus":
		if c.VUs <= 0 || c.VUs > 100_000 {
			return bad("Virtual users must be between 1 and 100000")
		}
		if c.DurationSec == 0 && c.Iterations == 0 {
			return bad("Set a duration or a number of iterations")
		}
	default:
		return bad("The mode must be rate or vus")
	}
	if c.TimeoutMs <= 0 {
		c.TimeoutMs = 30_000
	}
	if c.CallbackTimeoutMs <= 0 {
		c.CallbackTimeoutMs = 30_000
	}
	if c.AbortMinSamples <= 0 {
		c.AbortMinSamples = 100
	}
	c.FailedSamples = min(max(c.FailedSamples, 0), 500)
	for _, t := range c.Thresholds {
		if !slices.Contains([]string{"<", "<=", ">", ">="}, t.Op) {
			return bad("A threshold needs one of the operators < <= > >=")
		}
		if _, isPercentile := percentile(t.Metric); !isPercentile && !slices.Contains([]string{"avg", "min", "max", "errorRate", "checkRate", "rps", "dropped", "cbP95", "cbTimeoutRate", "deliveredRate"}, t.Metric) {
			return bad("Unknown threshold %q", t.Metric)
		}
	}
	return nil
}

func percentile(name string) (float64, bool) {
	if !strings.HasPrefix(name, "p") {
		return 0, false
	}
	if name == "p999" {
		return 99.9, true
	}
	f, err := strconv.ParseFloat(name[1:], 64)
	return f, err == nil && f > 0 && f <= 100
}

// New checks the settings. Nothing is sent before Do.
func New(o Options) (*Run, error) {
	if err := check(&o.Config); err != nil {
		return nil, err
	}
	if o.Rows != nil && o.Rows.Len() == 0 {
		o.Rows = nil
	}
	var reqs []*model.Request
	if o.Sender != nil {
		t := o.Sender.Target()
		o.Requests = nil
		reqs = append(reqs, (&model.Request{ID: t.ID, Name: t.Name, Method: t.Method, URL: t.URL}))
	}
	for _, r := range o.Requests {
		if r.IsHTTP() {
			reqs = append(reqs, r.Clone().Normalize())
		}
	}
	if len(reqs) == 0 {
		return nil, model.Errf(400, "Nothing to run: choose at least one HTTP request (WebSocket, SSE and gRPC requests cannot be load tested)")
	}
	o.Requests = reqs
	if o.ID == "" {
		o.ID = model.UUID()
	}
	if o.Emit == nil {
		o.Emit = func(string, any) {}
	}
	if o.Config.Name == "" {
		o.Config.Name = describe(o)
	}
	r := &Run{o: o, cfg: o.Config, soft: make(chan struct{}), vars: engine.NewScopes(o.Environment, o.Collection, o.Globals), total: newMetrics("All requests"), seconds: map[int]*second{}, step: 1, sent: -1,
		status: "running", phase: "running", totals: map[string]int64{}, toEnd: o.Config.UntilDone}
	r.ctx, r.hard = context.WithCancel(context.Background())
	r.cb.Statuses = map[string]int64{}
	r.sampling.Store(r.cfg.FailedSamples > 0)
	conc := r.cfg.VUs
	if r.cfg.Mode == "rate" {
		r.plan, conc = ratePlan(r.cfg), r.cfg.MaxInFlight
	}
	r.boxes = make(chan *engine.Sandbox, min(conc, 256))
	if o.Sender != nil {
		return r.finishNew(reqs), nil
	}
	r.pool = engine.NewPool(r.cfg.KeepAlive == nil || *r.cfg.KeepAlive, conc)
	for _, q := range reqs {
		r.per = append(r.per, newMetrics(q.Name))
		r.scripts = r.scripts || engine.HasScripts(q, o.Collection)
		own := false
		for _, a := range q.Assertions {
			own = own || a.Type == "status" && (a.Enabled == nil || *a.Enabled)
		}
		r.checked = append(r.checked, own)
	}
	return r, nil
}

func (r *Run) finishNew(reqs []*model.Request) *Run {
	for _, q := range reqs {
		r.per = append(r.per, newMetrics(q.Name))
		r.checked = append(r.checked, true)
	}
	return r
}

func describe(o Options) string {
	name := o.Requests[0].Name
	if len(o.Requests) > 1 && o.Collection != nil {
		name = o.Collection.Name
	}
	if o.Target != "" {
		name += " on " + o.Target
	}
	switch c := o.Config; {
	case c.Mode == "vus":
		return fmt.Sprintf("%s @ %d users", name, c.VUs)
	case c.UseStages:
		return name + " @ stages"
	default:
		return name + " @ " + strconv.FormatFloat(c.TPS, 'f', -1, 64) + " TPS"
	}
}

func (r *Run) ID() string   { return r.o.ID }
func (r *Run) Name() string { return r.cfg.Name }

// Config are the settings without the data rows, which may be large and contain phone numbers.
func (r *Run) Config() model.RunConfig {
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.cfg
	c.Data.Rows = []map[string]any{}
	return c
}

func (r *Run) elapsed() float64 {
	if !r.endedAt.IsZero() {
		return r.endedAt.Sub(r.startedAt).Seconds()
	}
	return time.Since(r.startedAt).Seconds()
}

// Do runs the test and returns when everything has ended. Cancelling ctx ends it at once.
func (r *Run) Do(ctx context.Context) *Result {
	defer r.hard()
	defer roomy()()
	stop := context.AfterFunc(ctx, func() { r.end("aborted", "ApiStorm was closed"); r.hard() })
	defer stop()
	r.mu.Lock()
	r.startedAt = time.Now()
	r.statsFrom = r.startedAt
	r.mu.Unlock()
	r.o.Emit("run-started", r.Progress(true))
	ticks := make(chan struct{})
	var ticker sync.WaitGroup
	ticker.Go(func() {
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-ticks:
				return
			case <-t.C:
				r.tick()
			}
		}
	})
	if r.cfg.Mode == "vus" {
		r.users()
	} else {
		r.rate()
	}
	r.unpause()
	r.setPhase("draining")
	r.drain()
	r.mu.Lock()
	r.answeredAt = time.Now()
	r.mu.Unlock()
	if r.cfg.TrackCallbacks && r.o.Tracker != nil {
		r.setPhase("waiting for callbacks")
		until := time.Now().Add(time.Duration(r.cfg.CallbackTimeoutMs)*time.Millisecond + time.Second)
		for r.callbacks.Load() > 0 && time.Now().Before(until) && r.ctx.Err() == nil {
			time.Sleep(50 * time.Millisecond)
		}
		r.o.Tracker.Untrack(r.o.ID)
	}
	close(ticks)
	ticker.Wait()
	if r.o.Sender != nil {
		r.o.Sender.Close()
	} else {
		r.pool.Close()
	}

	r.mu.Lock()
	r.endedAt = time.Now()
	r.finalize(true)
	r.phase = "done"
	switch r.status {
	case "running":
		r.status = "completed"
	case "stopping":
		r.status = "stopped"
	}
	r.mu.Unlock()
	res := r.result()
	r.o.Emit("run-finished", res.Progress)
	return res
}

var (
	roomyMu sync.Mutex
	roomyN  int
	normal  int
)

// roomy lets the garbage collector run less often while load tests run: up to 50 % more requests for some memory.
func roomy() func() {
	roomyMu.Lock()
	defer roomyMu.Unlock()
	if roomyN++; roomyN == 1 {
		normal = debug.SetGCPercent(400)
	}
	return sync.OnceFunc(func() {
		roomyMu.Lock()
		defer roomyMu.Unlock()
		if roomyN--; roomyN == 0 {
			debug.SetGCPercent(normal)
		}
	})
}

func (r *Run) setPhase(p string) { r.mu.Lock(); r.phase = p; r.mu.Unlock() }

// Stop lets running requests finish. A second call ends them.
func (r *Run) Stop() {
	r.mu.Lock()
	again := r.stopped
	r.mu.Unlock()
	if again {
		r.hard()
		return
	}
	r.end("stopping", "Stopped by user")
}

func (r *Run) end(status, reason string) {
	r.mu.Lock()
	if r.status == "running" {
		r.status, r.reason = status, reason
	}
	r.stopped = true
	r.mu.Unlock()
	r.softOnce.Do(func() { close(r.soft) })
}

func (r *Run) ending() bool {
	select {
	case <-r.soft:
		return true
	default:
		return false
	}
}

// pause waits and reports false when the test was stopped meanwhile.
func (r *Run) pause(d time.Duration) bool {
	if d <= 0 {
		return !r.ending()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-r.soft:
		return false
	case <-t.C:
		return true
	}
}

func (r *Run) drain() {
	grace := time.Duration(r.cfg.GracefulStopSec * float64(time.Second))
	if !r.ending() { // the end of the plan: every request may use its full time
		grace = max(grace, time.Duration(r.cfg.TimeoutMs)*time.Millisecond+2*time.Second)
	}
	done := make(chan struct{})
	go func() { r.wg.Wait(); close(done) }()
	for limit := time.After(grace); ; {
		select {
		case <-done:
			return
		case <-r.soft: // stopped while waiting: the shorter time counts
			select {
			case <-done:
			case <-r.ctx.Done():
				<-done
			case <-time.After(time.Duration(r.cfg.GracefulStopSec * float64(time.Second))):
				r.hard()
				<-done
			}
			return
		case <-limit:
			r.hard()
			<-done
			return
		}
	}
}

/* ------------------------------------------------------------- scheduling */

func (r *Run) rate() {
	limit := int64(r.cfg.MaxInFlight)
	queue := r.cfg.Saturation == "queue"
	var skipped int64
	for !r.ending() {
		if !r.waitPaused() {
			return
		}
		r.mu.Lock()
		el, total := r.planTime(), r.plan.seconds()
		due := int64(r.planned + r.plan.arrivals(min(el, total)) + 1e-9)
		if r.toEnd && el > total { // the rate was lowered: go on with it
			due = int64(r.planned + r.plan.arrivals(total) + (el-total)*r.plan.rate(total))
		}
		r.mu.Unlock()
		full := false
		var drop int64
		for r.scheduled.Load() < due {
			if r.paused.Load() {
				break
			}
			if r.cfg.MaxIterations > 0 && r.started.Load()+skipped+drop >= r.cfg.MaxIterations {
				full = true
				break
			}
			if r.inFlight.Load() >= limit {
				if queue {
					break
				}
				r.scheduled.Add(1)
				drop++
				continue
			}
			r.scheduled.Add(1)
			n := r.started.Add(1) - 1
			r.enter()
			r.wg.Go(func() {
				defer r.leave()
				r.iteration(int(n), 0)
			})
		}
		skipped += drop
		backlog := max(0, due-r.scheduled.Load())
		over := el >= total && !r.toEnd
		giveUp := over && queue && el > total+max(r.cfg.GracefulStopSec, 1)
		if giveUp {
			drop += backlog
		}
		r.mu.Lock()
		r.backlog = backlog
		if drop > 0 {
			r.dropped += drop
			r.second().Dropped += float64(drop)
		}
		if giveUp {
			r.backlog = 0
		}
		r.mu.Unlock()
		if full || over && (!queue || backlog == 0) || giveUp {
			return
		}
		time.Sleep(time.Millisecond)
	}
}

func (r *Run) users() {
	ramp := time.Duration(r.cfg.RampUpSec * float64(time.Second))
	end := r.startedAt.Add(ramp + time.Duration(r.cfg.DurationSec*float64(time.Second)))
	if r.cfg.DurationSec <= 0 {
		end = r.startedAt.AddDate(1, 0, 0) // until the iterations are done
	}
	deadline := func() time.Time { // pauses do not count
		r.mu.Lock()
		defer r.mu.Unlock()
		d := end.Add(r.pausedFor)
		if !r.pausedAt.IsZero() {
			d = d.Add(time.Since(r.pausedAt))
		}
		return d
	}
	over := func() bool { return !time.Now().Before(deadline()) }
	var slots sync.Mutex
	next := r.startedAt
	slot := func() bool { // spreads the iterations of all users evenly
		r.mu.Lock()
		limit := r.cfg.RateLimit
		r.mu.Unlock()
		if limit <= 0 {
			return true
		}
		slots.Lock()
		if now := time.Now(); next.Before(now) {
			next = now
		}
		at := next
		next = next.Add(time.Duration(float64(time.Second) / limit))
		slots.Unlock()
		return at.Before(deadline()) && r.pause(time.Until(at))
	}
	for vu := range r.cfg.VUs {
		r.wg.Go(func() {
			if ramp > 0 && !r.pause(ramp*time.Duration(vu)/time.Duration(r.cfg.VUs)) {
				return
			}
			for r.waitPaused() && !over() {
				if n := r.scheduled.Add(1); r.cfg.Iterations > 0 && n > r.cfg.Iterations {
					r.scheduled.Add(-1)
					return
				}
				if !slot() {
					r.scheduled.Add(-1)
					return
				}
				n := r.started.Add(1) - 1
				r.enter()
				r.iteration(int(n), vu+1)
				r.leave()
				if d := min(r.think(), time.Until(deadline())); d > 0 && !r.pause(d) {
					return
				}
			}
		})
	}
	ended := make(chan struct{})
	go func() { r.wg.Wait(); close(ended) }()
	for !over() { // drain limits how long the last requests may take
		select {
		case <-ended:
			return
		case <-r.soft:
			return
		case <-time.After(min(max(time.Until(deadline()), time.Millisecond), 100*time.Millisecond)):
		}
	}
}

func (r *Run) think() time.Duration {
	d := time.Duration(r.cfg.ThinkTimeMs) * time.Millisecond
	if j := r.cfg.ThinkJitterMs; j > 0 {
		d += time.Duration(rand.Float64() * float64(j) * float64(time.Millisecond))
	}
	return d
}

func (r *Run) enter() {
	n := int(r.inFlight.Add(1))
	r.mu.Lock()
	r.iterations.Started++
	r.peak = max(r.peak, n)
	s := r.second()
	s.Started++
	s.InFlight = max(s.InFlight, n)
	r.mu.Unlock()
}

func (r *Run) leave() { r.inFlight.Add(-1) }

/* -------------------------------------------------------------- iteration */

func (r *Run) row(n int) map[string]any {
	if g := r.o.Rows; g != nil {
		if r.cfg.Data.Mode == "random" {
			return g.Row(rand.Int64N(g.Len()))
		}
		return g.Row(int64(n) % g.Len())
	}
	rows := r.cfg.Data.Rows
	switch {
	case len(rows) == 0:
		return nil
	case r.cfg.Data.Mode == "random":
		return rows[rand.IntN(len(rows))]
	}
	return rows[n%len(rows)]
}

// scopes gives scripts their own copy of the variables. Without scripts nothing writes, so all share one.
func (r *Run) scopes(data map[string]any) (*engine.Scopes, *engine.Changes) {
	s := &engine.Scopes{Local: map[string]string{}, Data: make(map[string]string, len(data))}
	for k, v := range data {
		s.Data[k] = ojson.String(ojson.From(v))
	}
	if !r.scripts {
		s.Env, s.Collection, s.Globals = r.vars.Env, r.vars.Collection, r.vars.Globals
		return s, nil
	}
	r.varsMu.Lock()
	defer r.varsMu.Unlock()
	s.Env, s.Collection, s.Globals = maps.Clone(r.vars.Env), maps.Clone(r.vars.Collection), maps.Clone(r.vars.Globals)
	return s, engine.NewChanges()
}

func (r *Run) keep(s *engine.Scopes, c *engine.Changes) {
	if c == nil || len(c.Env)+len(c.Collection)+len(c.Globals) == 0 {
		return
	}
	r.varsMu.Lock()
	defer r.varsMu.Unlock()
	for _, x := range []struct {
		to, from map[string]string
		ch       map[string]bool
	}{{r.vars.Env, s.Env, c.Env}, {r.vars.Collection, s.Collection, c.Collection}, {r.vars.Globals, s.Globals, c.Globals}} {
		for k, set := range x.ch {
			if set {
				x.to[k] = x.from[k]
			} else {
				delete(x.to, k)
			}
		}
	}
}

func (r *Run) iteration(n, vu int) {
	data := r.row(n)
	if r.o.Sender != nil {
		good := r.o.Sender.Send(r.ctx, n, vu, data, &Reporter{r})
		r.mu.Lock()
		r.iterations.Completed++
		if !good {
			r.iterations.Failed++
		}
		r.mu.Unlock()
		if d := r.think(); vu == 0 && d > 0 {
			r.pause(d)
		}
		return
	}
	scopes, changes := r.scopes(data)
	var box *engine.Sandbox
	if r.scripts {
		select {
		case box = <-r.boxes:
		default:
			box = engine.NewSandbox()
		}
		defer func() {
			select {
			case r.boxes <- box:
			default:
			}
		}()
	}
	failed := false
	defer func() {
		r.keep(scopes, changes)
		r.mu.Lock()
		r.iterations.Completed++
		if failed {
			r.iterations.Failed++
		}
		r.mu.Unlock()
	}()
	count := int(r.cfg.Iterations)
	for i, steps := 0, 0; i < len(r.o.Requests) && steps < len(r.o.Requests)*20 && r.ctx.Err() == nil; steps++ {
		req := r.o.Requests[i]
		sentAt := time.Now()
		out := engine.Execute(req, engine.Options{Ctx: r.ctx, Collection: r.o.Collection, Scopes: scopes, Changes: changes, CallbackBase: r.o.CallbackBase, Iteration: n, IterationCount: count, VU: vu, Data: data,
			Tokens: r.o.Tokens, Sandbox: box, ScriptTimeout: r.o.ScriptTimeout, KeepBody: r.sampling.Load(), NoRedirects: r.cfg.FollowRedirects != nil && !*r.cfg.FollowRedirects,
			Send: engine.SendOpts{Timeout: time.Duration(r.cfg.TimeoutMs) * time.Millisecond, Insecure: r.cfg.Insecure, Pool: r.pool, Origin: "run", MaxBody: 2 << 20, Allow: r.o.Allow},
			OnPrepared: func(p *engine.Prepared, id string) {
				sentAt = time.Now()
				if r.cfg.TrackCallbacks && r.o.Tracker != nil && req.Callback.CorrelateBy != "response" && id != "" && p.Contains(id) {
					r.track(id, req.Name, sentAt)
				}
			}})
		if out.Skipped {
			i++
			continue
		}
		res := out.Response
		if res == nil {
			res = &engine.Response{Err: out.Err}
			if res.Err == "" {
				res.Err = "The request was not sent"
			}
		}
		if r.ctx.Err() != nil && res.ErrCode == "ECANCELLED" {
			break // ended by the user, not a failure of the server
		}
		bad := res.Err != "" || !r.checked[i] && res.Status >= 400
		for _, c := range out.Checks {
			bad = bad || !c.Pass && !c.Skipped
		}
		r.record(i, out, res, bad)
		failed = failed || bad
		if r.cfg.TrackCallbacks && r.o.Tracker != nil && req.Callback.CorrelateBy == "response" && res.Err == "" {
			if v := engine.CorrelationValue(req, res); v != "" {
				r.track(v, req.Name, sentAt)
			} else {
				r.mu.Lock()
				r.cb.NoID++
				r.mu.Unlock()
			}
		}
		if res.Err != "" {
			break // the next requests usually need this one
		}
		if out.NextRequest != nil {
			if *out.NextRequest == "" {
				break
			}
			if j := slices.IndexFunc(r.o.Requests, func(x *model.Request) bool { return x.Name == *out.NextRequest || x.ID == *out.NextRequest }); j >= 0 {
				i = j
				continue
			}
		}
		i++
	}
	if d := r.think(); vu == 0 && d > 0 {
		r.pause(d)
	}
}

func (r *Run) record(i int, out *engine.Result, res *engine.Response, failed bool) {
	r.recordAs(strconv.Itoa(res.Status), i, out, res, failed)
}

func (r *Run) recordAs(code string, i int, out *engine.Result, res *engine.Response, failed bool) {
	if res.Err != "" {
		code = "ERR"
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.per[i].record(code, res, out.Checks, failed)
	r.total.record(code, res, out.Checks, failed)
	r.totals[code]++
	s := r.second()
	s.Completed++
	s.BytesIn += float64(res.BytesIn)
	s.BytesOut += float64(res.BytesOut)
	s.status(res.Status, res.Err != "")
	if res.Err == "" {
		s.latency(res.Timings.Total)
	}
	if !failed {
		return
	}
	s.Failed++
	if len(r.samples) >= r.cfg.FailedSamples {
		return
	}
	req := r.o.Requests[i]
	x := Sample{At: time.Now(), T: r2(r.elapsed()), Request: req.Name, Method: req.Method, URL: req.URL, Status: res.Status, Error: res.Err, TimeMs: res.Timings.Total, Body: cut(string(res.Body), 2000)}
	if out.Prepared != nil {
		x.Method, x.URL = out.Prepared.Method, out.Prepared.URL
	}
	for _, c := range out.Checks {
		if !c.Pass && !c.Skipped {
			x.FailedChecks = append(x.FailedChecks, c)
		}
	}
	r.samples = append(r.samples, x)
	r.sampling.Store(len(r.samples) < r.cfg.FailedSamples)
}

func (r *Run) track(id, name string, sentAt time.Time) { r.expect(id, name, sentAt, nil) }

func (r *Run) expect(id, name string, sentAt time.Time, done func(Callback, time.Duration, bool)) {
	r.callbacks.Add(1)
	r.mu.Lock()
	r.cb.Tracked++
	r.mu.Unlock()
	r.o.Tracker.Track(id, r.o.ID, sentAt, time.Duration(r.cfg.CallbackTimeoutMs)*time.Millisecond, func(c Callback, d time.Duration) {
		defer r.callbacks.Add(-1)
		if done != nil {
			done(c, d, true)
		}
		ms := float64(max(d, 0)) / float64(time.Millisecond)
		r.mu.Lock()
		defer r.mu.Unlock()
		r.cb.Received++
		if c.Status != "" {
			k := cut(c.Status, 40)
			if _, known := r.cb.Statuses[k]; !known && len(r.cb.Statuses) >= maxNames {
				k = "other"
			}
			r.cb.Statuses[k]++
		}
		r.cbHist.Add(ms)
		if r.endedAt.IsZero() {
			s := r.second()
			s.CBReceived++
			s.cb.Add(ms)
		}
		if len(r.cbSamples) < 10 {
			r.cbSamples = append(r.cbSamples, CallbackSample{name, id, r2(ms), c.Method, c.Path, c.Status, cut(c.Body, 1000)})
		}
	}, func() {
		defer r.callbacks.Add(-1)
		if done != nil {
			done(Callback{}, 0, false)
		}
		r.mu.Lock()
		r.cb.Timeouts++
		r.mu.Unlock()
	})
}

/* -------------------------------------------------------------- reporting */

// second is the current one. The caller holds the lock.
func (r *Run) second() *second {
	t := int(time.Since(r.startedAt).Seconds())
	s := r.seconds[t]
	if s == nil {
		s = newSecond(t)
		r.seconds[t] = s
	}
	return s
}

// finalize moves finished seconds into the timeline. The caller holds the lock.
func (r *Run) finalize(all bool) {
	el := r.elapsed()
	now := int(el)
	last := r.from - 1
	if n := len(r.timeline); n > 0 {
		last = r.timeline[n-1].T + r.timeline[n-1].n - 1
	}
	end := now - 1
	if all {
		end = now
	}
	for t := last + 1; t <= end; t++ {
		s := r.seconds[t]
		if s == nil {
			if t == now {
				break
			}
			s = newSecond(t) // nothing happened: the charts still need the point
		}
		delete(r.seconds, t)
		if r.cfg.Mode == "rate" {
			if r.paused.Load() {
				s.Target = p2(0)
			} else if x := r.planTime() - (el - float64(t) - 0.5); x <= r.plan.seconds() || r.toEnd {
				s.Target = p2(r.plan.rate(max(0, x)))
			}
		} else if r.cfg.RateLimit > 0 {
			s.Target = p2(r.cfg.RateLimit)
		}
		s.Partial = t == now // incomplete: would look like a drop in the charts
		p := s.done()
		if n := len(r.timeline); n > 0 && r.timeline[n-1].n < r.step {
			r.timeline[n-1] = merge(r.timeline[n-1], p)
		} else {
			r.timeline = append(r.timeline, p)
		}
	}
	for len(r.timeline) > maxPoints {
		half := r.timeline[:0:0]
		for i := 0; i < len(r.timeline); i += 2 {
			if i+1 < len(r.timeline) {
				half = append(half, merge(r.timeline[i], r.timeline[i+1]))
			} else {
				half = append(half, r.timeline[i])
			}
		}
		r.timeline, r.step = half, r.step*2
	}
}

func (r *Run) tick() {
	r.mu.Lock()
	r.finalize(false)
	pct := r.cfg.AbortOnErrorRatePct
	rate := 0.0
	if r.total.Count > 0 {
		rate = float64(r.total.Failed) / float64(r.total.Count) * 100
	}
	abort := pct > 0 && r.status == "running" && r.total.Count >= r.cfg.AbortMinSamples && rate > pct
	r.mu.Unlock()
	if abort {
		r.end("aborted", fmt.Sprintf("Error rate %.1f%% is above %g%%", rate, pct))
	}
	r.o.Emit("run-progress", r.Progress(false))
}

// Reset sets all statistics to zero while the test goes on, for example after a warm-up.
func (r *Run) Reset() {
	r.mu.Lock()
	r.total = newMetrics(r.total.Name)
	for i, m := range r.per {
		r.per[i] = newMetrics(m.Name)
	}
	r.iterations, r.dropped, r.peak = Counts{}, 0, int(r.inFlight.Load())
	r.samples, r.cbSamples, r.timeline, r.step = nil, nil, nil, 1
	clear(r.seconds)
	r.cbHist = Histogram{}
	r.cb = Callbacks{Tracked: r.callbacks.Load(), Statuses: map[string]int64{}}
	r.statsFrom, r.pausedBefore = time.Now(), r.pauses()
	r.from = int(r.elapsed())
	r.sent = r.from - 1
	r.resetAt = p2(r.elapsed())
	r.sampling.Store(r.cfg.FailedSamples > 0)
	at := *r.resetAt
	r.mu.Unlock()
	r.o.Emit("run-reset", map[string]any{"id": r.o.ID, "resetAtSec": at})
}

// Progress is a copy of the current numbers. Without full only new points of the timeline are included.
func (r *Run) Progress(full bool) Progress {
	r.mu.Lock()
	defer r.mu.Unlock()
	end := time.Now()
	if !r.answeredAt.IsZero() {
		end = r.answeredAt // waiting for late callbacks must not lower the requests per second
	}
	secs := max(0, (end.Sub(r.statsFrom) - r.pauses() + r.pausedBefore).Seconds())
	p := Progress{ID: r.o.ID, Name: r.cfg.Name, By: r.o.By, Source: r.o.Source, TargetName: r.o.Target, Mode: r.cfg.Mode, Protocol: "http", Status: r.status, Phase: r.phase, Reason: r.reason, StartedAt: r.startedAt, ElapsedSec: r2(r.elapsed()),
		PlannedSec: r.cfg.DurationSec + r.cfg.RampUpSec, Summary: r.total.snapshot(secs), Distribution: r.total.hist.Distribution(40), HeatEdges: HeatEdges, ResetAtSec: r.resetAt, Step: r.step, Timeline: []Point{}}
	if !r.endedAt.IsZero() {
		at := r.endedAt
		p.EndedAt = &at
	}
	if r.o.Sender != nil {
		p.Protocol = r.o.Sender.Protocol()
	}
	p.Live = Live{Paused: r.paused.Load(), InFlight: int(r.inFlight.Load()), InFlightMax: r.peak, Scheduled: r.scheduled.Load(), Dropped: r.dropped, Backlog: r.backlog, Iterations: r.iterations}
	if r.cfg.Mode == "rate" {
		p.PlannedSec = r2(r.planFrom + r.plan.seconds() + r.pauses().Seconds())
		p.Live.TargetRPS = p2(r.plan.rate(min(r.planTime(), r.plan.seconds())))
	} else if r.cfg.RateLimit > 0 {
		p.Live.TargetRPS = p2(r.cfg.RateLimit)
	}
	if n := len(r.timeline); n > 0 {
		p.Live.CurrentRPS = r.timeline[n-1].Completed
	}
	for _, m := range r.per {
		p.PerRequest = append(p.PerRequest, m.snapshot(secs))
	}
	p.Callbacks = r.cb
	p.Callbacks.Pending, p.Callbacks.Latency, p.Callbacks.Statuses = r.callbacks.Load(), r.cbHist.Summary(), maps.Clone(r.cb.Statuses)
	if full {
		p.Timeline = append(p.Timeline, r.timeline...)
		return p
	}
	for _, x := range r.timeline {
		if x.T > r.sent && x.n == r.step { // merged points only when they are complete
			p.Timeline = append(p.Timeline, x)
		}
	}
	if n := len(p.Timeline); n > 0 {
		r.sent = p.Timeline[n-1].T
	}
	return p
}

// Totals are the responses by status since the start, for Prometheus counters, which must never go back.
func (r *Run) Totals() map[string]int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return maps.Clone(r.totals)
}

func (r *Run) rows() int {
	if r.o.Rows != nil {
		return int(r.o.Rows.Len())
	}
	return len(r.cfg.Data.Rows)
}

func (r *Run) result() *Result {
	res := &Result{Progress: r.Progress(true), Config: r.Config(), DataRows: r.rows(), Thresholds: []Verdict{}, Samples: []Sample{}, CallbackSamples: []CallbackSample{}}
	if r.o.Collection != nil {
		res.Target.Collection = r.o.Collection.Name
	}
	if r.o.Environment != nil {
		res.Target.Environment = r.o.Environment.Name
	}
	for _, q := range r.o.Requests {
		res.Target.Requests = append(res.Target.Requests, TargetRequest{q.ID, q.Name, q.Method, q.URL})
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	res.Samples = append(res.Samples, r.samples...)
	res.CallbackSamples = append(res.CallbackSamples, r.cbSamples...)
	res.Passed = res.Status == "completed" && res.Summary.Count > 0
	for _, t := range r.cfg.Thresholds {
		v := Verdict{Threshold: t, Actual: r.actual(t.Metric, res)}
		if v.Actual != nil {
			switch a := *v.Actual; t.Op {
			case "<":
				v.Pass = a < t.Value
			case "<=":
				v.Pass = a <= t.Value
			case ">":
				v.Pass = a > t.Value
			case ">=":
				v.Pass = a >= t.Value
			}
		}
		res.Passed = res.Passed && v.Pass
		res.Thresholds = append(res.Thresholds, v)
	}
	return res
}

// Delivered recognises the usual names for success in delivery reports.
func Delivered(status string) bool {
	return slices.Contains([]string{"DELIVRD", "DELIVERED", "DELIVERED_TO_HANDSET", "OK", "SUCCESS"}, strings.ToUpper(status))
}

func (r *Run) actual(metric string, res *Result) *float64 {
	if p, isPercentile := percentile(metric); isPercentile {
		return r.total.hist.Percentiles(p)[0]
	}
	s := res.Summary
	switch metric {
	case "avg":
		return s.Latency.Avg
	case "min":
		return s.Latency.Min
	case "max":
		return s.Latency.Max
	case "rps":
		return &s.RPS
	case "dropped":
		return p2(float64(res.Live.Dropped))
	case "cbP95":
		return res.Callbacks.Latency.P95
	case "deliveredRate":
		n := res.Callbacks.Received + res.Callbacks.Timeouts
		if n == 0 {
			return nil
		}
		good := int64(0)
		for k, v := range res.Callbacks.Statuses {
			if Delivered(k) {
				good += v
			}
		}
		return p2(float64(good) / float64(n) * 100)
	case "cbTimeoutRate":
		return p2(float64(res.Callbacks.Timeouts) / float64(max(res.Callbacks.Tracked, 1)) * 100)
	}
	if s.Count == 0 {
		return nil // nothing was measured, which is not the same as no errors
	}
	if metric == "errorRate" {
		return &s.ErrorRate
	}
	var pass, all int64
	for _, c := range s.Checks {
		pass, all = pass+c.Pass, all+c.Pass+c.Fail
	}
	if all == 0 {
		return nil
	}
	return p2(float64(pass) / float64(all) * 100)
}
