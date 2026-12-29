package server

import (
	"encoding/csv"
	"encoding/json"
	"fmt"
	"maps"
	"net"
	"path"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"apistorm/internal/convert"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/smpp"
	"apistorm/internal/store"
	"apistorm/internal/suite"
)

// RunTarget is what a load test sends: one request, or the requests of a collection one after the other.
type RunTarget struct {
	Type         string         `json:"type"`
	Request      *model.Request `json:"request,omitempty"`
	CollectionID string         `json:"collectionId"`
	RequestIDs   []string       `json:"requestIds,omitempty"`
	// type smpp
	ConnectionIDs []string     `json:"connectionIds,omitempty"`
	Message       *smpp.Submit `json:"message,omitempty"`
	KeepMessages  bool         `json:"keepMessages,omitempty"` // write a file with every message
}

// Preset is a saved load test.
type Preset struct {
	ID            string          `json:"id"`
	Rev           int64           `json:"rev,omitempty"`
	Name          string          `json:"name"`
	Config        model.RunConfig `json:"config"`
	Target        RunTarget       `json:"target"`
	EnvironmentID string          `json:"environmentId"`
	TargetIDs     []string        `json:"targetIds"` // hosts or versions; every one gets its own run
	SavedAt       string          `json:"savedAt"`
}

func (p *Preset) check() error {
	if p.Name = strings.TrimSpace(p.Name); p.Name == "" {
		return model.Errf(400, "The load test needs a name")
	}
	if p.TargetIDs == nil {
		p.TargetIDs = []string{}
	}
	p.SavedAt = time.Now().UTC().Format(time.RFC3339)
	return nil
}

func (p *Preset) UnmarshalJSON(b []byte) error {
	type plain Preset
	x := plain{Config: model.DefaultRun()}
	if err := json.Unmarshal(b, &x); err != nil {
		return err
	}
	*p = Preset(x)
	return nil
}

type liveRun struct {
	*load.Run
	sent map[string]int64 // already added to the traffic
	done time.Time

	overSMPP bool
}

type runs struct {
	s  *Server
	mu sync.Mutex
	m  map[string]*liveRun
	wg sync.WaitGroup
}

func (r *runs) active() []*liveRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*liveRun
	for _, x := range r.m {
		if x.done.IsZero() {
			out = append(out, x)
		}
	}
	return out
}

func (r *runs) get(id string) *liveRun {
	r.mu.Lock()
	defer r.mu.Unlock()
	if x := r.m[id]; x != nil && x.done.IsZero() {
		return x
	}
	return nil
}

// forward adds the responses of all runs to the traffic view. Finished runs stay a minute, so that Prometheus sees their last values.
func (r *runs) forward() {
	r.mu.Lock()
	defer r.mu.Unlock()
	for id, x := range r.m {
		now := x.Totals()
		if x.overSMPP { // counted by the connection
			clear(now)
		}
		for code, n := range now {
			status, _ := strconv.Atoi(code)
			r.s.traffic.add("load", status, n-x.sent[code])
		}
		x.sent = now
		if !x.done.IsZero() && time.Since(x.done) > time.Minute {
			delete(r.m, id)
		}
	}
}

/* ------------------------------------------------------------------- start */

type startRun struct {
	Config        json.RawMessage `json:"config"`
	Target        RunTarget       `json:"target"`
	EnvironmentID string          `json:"environmentId"`
	TargetIDs     []string        `json:"targetIds"`
	Confirmed     []string        `json:"confirmed"`
	adhoc

	source string
	cfg    *model.RunConfig // instead of Config
}

// needsConfirmation is an error that the page turns into a question.
type needsConfirmation struct {
	msg     string
	details ok
}

func (e *needsConfirmation) Error() string { return e.msg }

func (s *Server) unconfirmed(l []*suite.Target, confirmed []string) []ok {
	var ask []ok
	for _, t := range l {
		if t.Production && !slices.Contains(confirmed, t.ID) {
			ask = append(ask, ok{"id": t.ID, "name": t.Name})
		}
	}
	return ask
}

func (s *Server) targets(ids []string, def *model.Environment) ([]*suite.Target, error) {
	var out []*suite.Target
	for _, id := range ids {
		d, err := s.st.Get("target", id)
		if err != nil {
			return nil, model.Errf(400, "A target of this test was deleted. Edit the test.")
		}
		x := &suite.Target{}
		if err := json.Unmarshal(d.Body, x); err != nil {
			return nil, err
		}
		x.ID = id
		if x.Env, err = s.environment(x.EnvironmentID); err != nil {
			return nil, err
		}
		if x.EnvironmentID != "" && x.Env == nil {
			return nil, model.Errf(400, "The environment of the target %q was deleted", x.Name)
		}
		if x.Env == nil { // a target without its own environment uses the selected one
			x.Env = def
		}
		out = append(out, x)
	}
	return out, nil
}

func (b *startRun) config() (model.RunConfig, error) {
	if b.cfg != nil {
		return *b.cfg, nil
	}
	cfg := model.DefaultRun()
	if len(b.Config) > 0 {
		if err := json.Unmarshal(b.Config, &cfg); err != nil {
			return cfg, model.Errf(400, "Invalid load test settings: %v", err)
		}
	}
	return cfg, nil
}

func (s *Server) runRequests(b *startRun) (*target, []*model.Request, error) {
	t := &target{CollectionID: b.Target.CollectionID, EnvironmentID: b.EnvironmentID, adhoc: b.adhoc}
	if err := s.surroundings(t); err != nil {
		return nil, nil, err
	}
	switch {
	case b.Target.Type == "request" && b.Target.Request != nil:
		r := b.Target.Request.Normalize()
		if !r.IsHTTP() {
			return nil, nil, model.Errf(400, "Load tests support HTTP requests only (WebSocket, SSE and gRPC requests cannot be load tested)")
		}
		return t, []*model.Request{r}, nil
	case b.Target.Type == "collection":
		if t.col == nil {
			return nil, nil, model.Errf(404, "Collection not found")
		}
		if len(b.Target.RequestIDs) == 0 {
			return t, t.col.Requests, nil
		}
		var out []*model.Request
		for _, id := range b.Target.RequestIDs {
			if r := t.col.Request(id); r != nil {
				out = append(out, r)
			}
		}
		return t, out, nil
	}
	return nil, nil, model.Errf(400, "Choose a request or collection to run")
}

type started struct {
	id, name string
	done     chan *load.Result
}

// startRuns starts one run, or one per chosen target.
func (s *Server) startRuns(u *store.User, b *startRun) ([]*started, error) {
	cfg, err := b.config()
	if err != nil {
		return nil, err
	}
	data, err := dataRows(&cfg)
	if err != nil {
		return nil, err
	}
	overSMPP := b.Target.Type == "smpp"
	var t *target
	var reqs []*model.Request
	if overSMPP {
		t = &target{EnvironmentID: b.EnvironmentID, adhoc: b.adhoc}
		err = s.surroundings(t)
	} else {
		t, reqs, err = s.runRequests(b)
	}
	if err != nil {
		return nil, err
	}
	hosts, err := s.allTargets(b.TargetIDs, &b.adhoc, t.env)
	if err != nil {
		return nil, err
	}
	if ask := s.unconfirmed(hosts, b.Confirmed); ask != nil {
		return nil, &needsConfirmation{"This puts load on production. Confirm it first.", ok{"confirm": ask}}
	}
	o := load.Options{By: u.Name, Source: b.source, Config: cfg, Requests: reqs, Collection: t.col, Environment: t.env, Globals: t.glob.Variables, CallbackBase: s.callbackBase(t.set), Tracker: s.rcv.hub, Tokens: s.tokens, Rows: data,
		ScriptTimeout: time.Duration(t.set.ScriptTimeoutMs) * time.Millisecond, Allow: allowed(t.set.LoadHosts), Emit: func(e string, v any) { s.hub.emit("", e, v) }}
	list := []load.Options{o}
	if overSMPP {
		if list, err = s.smppOptions(b, cfg, t.set, o); err != nil {
			return nil, err
		}
	} else if len(hosts) > 0 {
		list = nil
		for _, h := range hosts {
			x := o
			x.Requests, x.Environment = h.Prepare(reqs, t.col)
			x.Target = h.Name
			if x.Config.Name != "" && len(hosts) > 1 {
				x.Config.Name += " on " + h.Name
			}
			list = append(list, x)
		}
	}
	var ready []*load.Run
	for _, x := range list {
		r, err := load.New(x)
		if err != nil {
			return nil, err
		}
		ready = append(ready, r)
	}
	s.runs.mu.Lock()
	defer s.runs.mu.Unlock()
	if s.life.Err() != nil {
		return nil, model.Errf(503, "ApiStorm is closing")
	}
	n := 0
	for _, x := range s.runs.m {
		n += b2i(x.done.IsZero())
	}
	if n+len(ready) > t.set.MaxConcurrentRuns {
		return nil, model.Errf(429, "%d load tests are running and the limit is %d (it can be changed in Settings)", n, t.set.MaxConcurrentRuns)
	}
	if overSMPP && b.Target.KeepMessages {
		for i, x := range list {
			l, err := s.newMessageLog(ready[i].Name())
			if err != nil {
				return nil, err
			}
			j := x.Sender.(*smpp.Job) // the run has the same pointer
			j.Record, j.Done = l.add, l.close
		}
	}
	var out []*started
	for _, r := range ready {
		x := &liveRun{Run: r, sent: map[string]int64{}, overSMPP: overSMPP}
		s.runs.m[r.ID()] = x
		d := &started{r.ID(), r.Name(), make(chan *load.Result, 1)}
		out = append(out, d)
		s.runs.wg.Go(func() {
			res := r.Do(s.life)
			err := s.st.AddEntry(store.Entry{Kind: "run", ID: res.ID, Owner: u.ID, At: res.StartedAt.UnixMilli(), Body: body(runSummary(res)), Detail: body(res)})
			if err != nil {
				s.cfg.Log("cannot store the result of a load test: " + err.Error())
			}
			s.runs.mu.Lock()
			x.done = time.Now()
			s.runs.mu.Unlock()
			s.hub.emit("", "runs-changed", ok{"id": res.ID})
			d.done <- res
			if len(s.runs.active()) == 0 { // a fast test leaves much memory that nobody needs any more
				debug.FreeOSMemory()
			}
		})
	}
	return out, nil
}

// Free demo services of other people. They get load only when somebody lists them in the settings.
var demoHosts = []string{"httpbin.org", "httpbingo.org", "postman-echo.com", "reqres.in", "jsonplaceholder.typicode.com", "dummyjson.com", "petstore.swagger.io", "petstore3.swagger.io"}

// allowed builds the check for hosts that may get load. An empty list allows all but the demo services.
func allowed(hosts []string) func(string) error {
	return func(h string) error {
		h = strings.ToLower(h)
		name := h
		if x, _, err := net.SplitHostPort(h); err == nil {
			name = x
		}
		for _, p := range hosts {
			for _, x := range []string{h, name} {
				if fits, _ := path.Match(strings.ToLower(p), x); fits {
					return nil
				}
			}
		}
		if len(hosts) == 0 {
			for _, d := range demoHosts {
				if name == d || strings.HasSuffix(name, "."+d) {
					return fmt.Errorf("%s is a public demo service and must not get load; test your own server, or list it in Settings, allowed hosts", name)
				}
			}
			return nil
		}
		return fmt.Errorf("load tests to %s are not allowed (Settings, allowed hosts)", name)
	}
}

func runSummary(r *load.Result) ok {
	what := r.Target.Collection
	if len(r.Target.Requests) == 1 {
		what = r.Target.Requests[0].Name
	}
	m := r.Summary
	out := ok{"id": r.ID, "name": r.Name, "by": r.By, "status": r.Status, "reason": r.Reason, "startedAt": r.StartedAt, "endedAt": r.EndedAt, "elapsedSec": r.ElapsedSec, "mode": r.Mode, "protocol": r.Protocol, "target": what, "targetName": r.TargetName,
		"environment": r.Target.Environment, "source": r.Source, "count": m.Count, "rps": m.RPS, "errorRate": m.ErrorRate, "p50": m.Latency.P50, "p95": m.Latency.P95, "p99": m.Latency.P99, "passed": r.Passed, "thresholds": len(r.Thresholds), "callbacks": nil}
	if r.Callbacks.Tracked > 0 {
		out["callbacks"] = r.Callbacks
	}
	return out
}

/* ------------------------------------------------------------------ routes */

func (s *Server) startRun(c *call, b *startRun) (any, error) {
	l, err := s.startRuns(c.user, b)
	if err != nil {
		return nil, err
	}
	all := []ok{}
	for _, x := range l {
		all = append(all, ok{"id": x.id, "name": x.name})
	}
	return ok{"id": l[0].id, "name": l[0].name, "runs": all}, nil
}

func (s *Server) runRoutes() {
	crud(s, "/api/presets", "preset", func(p *Preset) (*string, *int64) { return &p.ID, &p.Rev }, func(p *Preset) string { return p.Name }, (*Preset).check)
	s.route("POST /api/presets/{id}/start", store.Editor, func(c *call) (any, error) {
		var b struct{ Confirmed []string }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		p, err := s.preset(c.id())
		if err != nil {
			return nil, err
		}
		if p.Config.Name == "" {
			p.Config.Name = p.Name
		}
		return s.startRun(c, &startRun{cfg: &p.Config, Target: p.Target, EnvironmentID: p.EnvironmentID, TargetIDs: p.TargetIDs, Confirmed: b.Confirmed})
	})

	s.route("GET /api/runs", store.Viewer, func(*call) (any, error) {
		list, err := s.st.Entries("run", "", 1000)
		if err != nil {
			return nil, err
		}
		saved := []any{}
		for _, e := range list {
			v, err := ojson.Parse(e.Body)
			if o, isObject := v.(*ojson.Object); err == nil && isObject {
				o.Set("keep", e.Keep)
				saved = append(saved, o)
			}
		}
		active := []load.Progress{}
		for _, r := range s.runs.active() {
			p := r.Progress(true)
			p.Timeline = []load.Point{}
			active = append(active, p)
		}
		slices.SortFunc(active, func(a, b load.Progress) int { return a.StartedAt.Compare(b.StartedAt) })
		return ok{"active": active, "runs": saved}, nil
	})
	s.route("POST /api/runs", store.Editor, func(c *call) (any, error) {
		b := &startRun{}
		if err := c.read(b); err != nil {
			return nil, err
		}
		return s.startRun(c, b)
	})
	s.route("DELETE /api/runs", store.Editor, func(c *call) (any, error) {
		n, err := s.st.DeleteEntries(store.Prune{Kind: "run", All: true})
		s.hub.emit("", "runs-changed", ok{})
		return ok{"deleted": n}, err
	})
	s.route("POST /api/runs/stop-all", store.Editor, func(*call) (any, error) {
		l := s.runs.active()
		for _, r := range l {
			r.Stop()
		}
		return ok{"stopped": len(l)}, nil
	})
	s.route("GET /api/runs/{id}", store.Viewer, func(c *call) (any, error) {
		if r := s.runs.get(c.id()); r != nil {
			return struct {
				load.Progress
				Config model.RunConfig `json:"config"`
			}{r.Progress(true), r.Config()}, nil
		}
		return s.runDetail(c, c.user.Can(store.Editor))
	})
	live := func(fn func(*liveRun) any) func(*call) (any, error) {
		return func(c *call) (any, error) {
			r := s.runs.get(c.id())
			if r == nil {
				return nil, model.Errf(404, "This load test is not running")
			}
			return fn(r), nil
		}
	}
	s.route("POST /api/runs/{id}/stop", store.Editor, live(func(r *liveRun) any { r.Stop(); return nil }))
	s.route("POST /api/runs/{id}/reset", store.Editor, live(func(r *liveRun) any { r.Reset(); return nil }))
	s.route("POST /api/runs/{id}/pause", store.Editor, live(func(r *liveRun) any { r.Pause(); return nil }))
	s.route("POST /api/runs/{id}/resume", store.Editor, live(func(r *liveRun) any { r.Resume(); return nil }))
	s.route("POST /api/runs/{id}/rate", store.Editor, func(c *call) (any, error) {
		var b struct{ TPS float64 }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		r := s.runs.get(c.id())
		if r == nil {
			return nil, model.Errf(404, "This load test is not running")
		}
		if b.TPS < 0 || b.TPS > 1_000_000 || b.TPS == 0 && r.Config().Mode == "rate" {
			return nil, model.Errf(400, "The rate must be between 0 and 1000000; use Pause to stop sending for a while")
		}
		r.SetRate(b.TPS)
		return nil, nil
	})
	s.route("POST /api/runs/{id}/keep", store.Editor, func(c *call) (any, error) {
		var b struct{ Keep bool }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		err := s.st.SetKeep("run", c.id(), b.Keep)
		s.hub.emit("", "runs-changed", ok{})
		return nil, err
	})
	s.route("DELETE /api/runs/{id}", store.Editor, func(c *call) (any, error) {
		if s.runs.get(c.id()) != nil {
			return nil, model.Errf(409, "Stop the load test first")
		}
		_, err := s.st.DeleteEntries(store.Prune{Kind: "run", ID: c.id()})
		s.hub.emit("", "runs-changed", ok{})
		return nil, err
	})
	s.route("GET /api/runs/{id}/export", store.Viewer, s.exportRun)
	s.route("POST /api/export/k6", store.Editor, func(c *call) (any, error) {
		b := &startRun{}
		if err := c.read(b); err != nil {
			return nil, err
		}
		t, reqs, err := s.runRequests(b)
		if err != nil {
			return nil, err
		}
		k := s.k6(t, reqs[0].Name, reqs)
		if k.Config, err = b.config(); err != nil {
			return nil, err
		}
		if b.Target.Type == "collection" {
			k.Name = t.col.Name
		}
		return ok{"script": convert.ToK6(k)}, nil
	})
}

func (s *Server) preset(id string) (*Preset, error) {
	d, err := s.st.Get("preset", id)
	if err != nil {
		return nil, err
	}
	p := &Preset{}
	return p, json.Unmarshal(d.Body, p)
}

// runDetail is a stored result, which may come from the Node version. Unless open is set, credentials are hidden.
func (s *Server) runDetail(c *call, open bool) (json.RawMessage, error) {
	e, err := s.st.Entry("run", c.id())
	if err != nil {
		return nil, err
	}
	if open {
		return e.Detail, nil
	}
	h, err := s.hider()
	if err != nil {
		return nil, err
	}
	if t := h.text(string(e.Detail)); json.Valid([]byte(t)) {
		return json.RawMessage(t), nil
	}
	return nil, model.Errf(500, "This result cannot be shown without credentials")
}

func (s *Server) exportRun(c *call) (any, error) {
	raw, err := s.runDetail(c, false) // reports are passed on to others
	if err != nil {
		return nil, err
	}
	r := &load.Result{}
	if err := json.Unmarshal(raw, r); err != nil {
		return nil, err
	}
	name := fmt.Sprintf("load-%.40s-%s", r.Name, r.StartedAt.Format("2006-01-02-1504"))
	switch c.query("format") {
	case "html":
		h, err := r.HTML()
		if err == nil {
			c.download(name+".html", "text/html", h)
		}
		return nil, err
	case "junit":
		x, err := r.JUnit()
		if err == nil {
			c.download(name+".xml", "application/xml", string(x))
		}
		return nil, err
	case "csv":
		var sb strings.Builder
		w := csv.NewWriter(&sb)
		_ = w.WriteAll(r.CSV())
		c.download(name+".csv", "text/csv", sb.String())
		return nil, nil
	}
	v, err := ojson.Parse(raw)
	if err != nil {
		return nil, err
	}
	c.download(name+".json", "application/json", ojson.Pretty(v))
	return nil, nil
}

/* -------------------------------------------------------------- Prometheus */

// metrics is for Prometheus. Label values of a run are its name, not its id, which would create a new series for every run.
func (s *Server) metrics(c *call) (any, error) {
	c.sent = true
	s.runs.forward()
	c.w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	var sb strings.Builder
	head := func(name, kind, help string) {
		fmt.Fprintf(&sb, "# HELP apistorm_%s %s\n# TYPE apistorm_%s %s\n", name, help, name, kind)
	}
	line := func(name string, v float64, labels ...string) {
		sb.WriteString("apistorm_" + name)
		for i := 0; i < len(labels); i += 2 {
			sb.WriteString([]string{",", "{"}[b2i(i == 0)] + labels[i] + `="` + esc.Replace(labels[i+1]) + `"`)
		}
		if len(labels) > 0 {
			sb.WriteString("}")
		}
		sb.WriteString(" " + strconv.FormatFloat(v, 'g', -1, 64) + "\n")
	}
	s.processMetrics(head, line)
	head("load_tests_running", "gauge", "Load tests that are running.")
	line("load_tests_running", float64(len(s.runs.active())))
	binds := s.smpp.views()
	if len(binds) > 0 {
		head("smpp_binds", "gauge", "Binds of the SMPP connections by state.")
	}
	for _, c := range binds {
		states := map[string]int{"bound": 0}
		for _, b := range c.Links {
			states[b.State]++
		}
		for _, k := range slices.Sorted(maps.Keys(states)) {
			line("smpp_binds", float64(states[k]), "connection", c.Name, "state", k)
		}
	}
	head("requests_total", "counter", "Requests by source (load tests, received callbacks, mock servers, SMPP) and status; 0 is a network error. SMPP answers count as 200 accepted, 429 too fast, 400 or 500 refused.")
	flows := s.named(s.traffic.views(1))
	s.traffic.mu.Lock()
	for _, f := range flows {
		if x := s.traffic.m[f.Source]; x != nil {
			for _, code := range slices.Sorted(maps.Keys(x.ever)) {
				line("requests_total", float64(x.ever[code]), "source", f.Source, "name", f.Name, "status", strconv.Itoa(code))
			}
		}
	}
	s.traffic.mu.Unlock()

	s.runs.mu.Lock()
	byName := map[string]*liveRun{}
	for _, r := range s.runs.m { // the newest of several runs with the same name
		if x := byName[r.Name()]; x == nil || r.Progress(true).StartedAt.After(x.Progress(true).StartedAt) {
			byName[r.Name()] = r
		}
	}
	s.runs.mu.Unlock()
	names := slices.Sorted(maps.Keys(byName))
	now := map[string]load.Progress{}
	for _, n := range names {
		now[n] = byName[n].Progress(true)
	}
	each := func(name, kind, help string, fn func(p load.Progress, l []string)) {
		if len(names) == 0 {
			return
		}
		head(name, kind, help)
		for _, n := range names {
			fn(now[n], []string{"test", n, "target", now[n].TargetName})
		}
	}
	each("load_rps", "gauge", "Responses per second.", func(p load.Progress, l []string) { line("load_rps", p.Live.CurrentRPS, l...) })
	each("load_target_rps", "gauge", "Planned iterations per second.", func(p load.Progress, l []string) {
		if p.Live.TargetRPS != nil {
			line("load_target_rps", *p.Live.TargetRPS, l...)
		}
	})
	each("load_in_flight", "gauge", "Iterations in progress.", func(p load.Progress, l []string) { line("load_in_flight", float64(p.Live.InFlight), l...) })
	each("load_dropped", "gauge", "Iterations that were not started, because too many were in progress.", func(p load.Progress, l []string) { line("load_dropped", float64(p.Live.Dropped), l...) })
	each("load_error_rate_percent", "gauge", "Failed requests in percent.", func(p load.Progress, l []string) { line("load_error_rate_percent", p.Summary.ErrorRate, l...) })
	each("load_latency_ms", "gauge", "Response time of the last seconds.", func(p load.Progress, l []string) {
		for i := len(p.Timeline) - 1; i >= 0; i-- {
			x := p.Timeline[i]
			if x.P50 == nil {
				continue
			}
			for q, v := range map[string]*float64{"0.5": x.P50, "0.95": x.P95, "0.99": x.P99} {
				if v != nil {
					line("load_latency_ms", *v, append(slices.Clone(l), "quantile", q)...)
				}
			}
			return
		}
	})
	each("load_callbacks", "gauge", "Expected callbacks by result.", func(p load.Progress, l []string) {
		if p.Callbacks.Tracked == 0 {
			return
		}
		for _, x := range []struct {
			name string
			n    int64
		}{{"received", p.Callbacks.Received}, {"timeout", p.Callbacks.Timeouts}, {"pending", p.Callbacks.Pending}} {
			line("load_callbacks", float64(x.n), append(slices.Clone(l), "result", x.name)...)
		}
	})
	s.tested.write(head, line)
	_, _ = c.w.Write([]byte(sb.String()))
	return nil, nil
}
