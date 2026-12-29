package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"apistorm/internal/cron"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/store"
	"apistorm/internal/suite"
)

type Trigger struct {
	Type    string  `json:"type"` // once, interval, cron or manual
	At      string  `json:"at,omitempty"`
	Every   float64 `json:"every,omitempty"`
	Unit    string  `json:"unit,omitempty"`
	StartAt string  `json:"startAt,omitempty"`
	Cron    string  `json:"cron,omitempty"`
}

type Bulk struct {
	CollectionID string   `json:"collectionId"`
	RequestIDs   []string `json:"requestIds"`
	Iterations   int64    `json:"iterations"`
	Concurrency  int      `json:"concurrency"`
	DelayMs      int      `json:"delayMs"`
	MaxErrorRate float64  `json:"maxErrorRate"`
}

type ScheduleState struct {
	NextRunAt  *time.Time `json:"nextRunAt"`
	LastRunAt  *time.Time `json:"lastRunAt"`
	LastStatus string     `json:"lastStatus"`
	RunCount   int        `json:"runCount"`
	Running    bool       `json:"running,omitempty"`
}

// Outcome is one execution of a schedule.
type Outcome struct {
	At         time.Time `json:"at"`
	Status     string    `json:"status"` // passed, failed, error, skipped or missed
	Summary    string    `json:"summary"`
	DurationMs int64     `json:"durationMs"`
	Manual     bool      `json:"manual,omitempty"`
	RunID      string    `json:"runId,omitempty"`
	TestID     string    `json:"testId,omitempty"`
}

type Schedule struct {
	ID            string `json:"id"`
	Rev           int64  `json:"rev,omitempty"`
	Name          string `json:"name"`
	Enabled       *bool  `json:"enabled"`
	Kind          string `json:"kind"` // request, bulk, loadtest or suite
	EnvironmentID string `json:"environmentId"`
	Request       *struct {
		CollectionID string `json:"collectionId"`
		RequestID    string `json:"requestId"`
	} `json:"request,omitempty"`
	Bulk     *Bulk `json:"bulk,omitempty"`
	LoadTest *struct {
		PresetID  string          `json:"presetId,omitempty"`
		Config    json.RawMessage `json:"config,omitempty"`
		Target    *RunTarget      `json:"target,omitempty"`
		TargetIDs []string        `json:"targetIds,omitempty"`
	} `json:"loadtest,omitempty"`
	Suite *struct {
		SuiteID string `json:"suiteId"`
	} `json:"suite,omitempty"`
	Trigger Trigger `json:"trigger"`
	Overlap string  `json:"overlap"` // skip or allow
	Notify  struct {
		WebhookURL    string `json:"webhookUrl"`
		OnlyOnFailure bool   `json:"onlyOnFailure"`
	} `json:"notify"`
	Confirmed []string      `json:"confirmed,omitempty"` // production targets somebody agreed to
	OwnerID   string        `json:"ownerId,omitempty"`
	Owner     string        `json:"owner,omitempty"`
	State     ScheduleState `json:"state"`
	History   []Outcome     `json:"history"`
	CreatedAt string        `json:"createdAt"`
}

type scheduler struct {
	s    *Server
	mu   sync.Mutex
	m    map[string]*Schedule
	busy map[string]int
	wg   sync.WaitGroup
}

const keptOutcomes = 50

func (v *Schedule) check() error {
	bad := func(f string, a ...any) error { return model.Errf(400, f, a...) }
	if v.Name = strings.TrimSpace(v.Name); v.Name == "" {
		v.Name = "Untitled schedule"
	}
	if v.Overlap != "allow" {
		v.Overlap = "skip"
	}
	switch t := &v.Trigger; t.Type {
	case "once":
		if _, err := time.Parse(time.RFC3339, t.At); err != nil {
			return bad("Choose a date and time")
		}
	case "interval":
		if unit(t.Unit) == 0 {
			return bad("The unit must be minutes, hours or days")
		}
		if t.Every <= 0 || t.Every > 100_000 {
			return bad("The interval must be greater than 0")
		}
		if time.Duration(t.Every*float64(unit(t.Unit))) < 10*time.Second {
			return bad("The shortest interval is 10 seconds")
		}
	case "cron":
		if _, err := cron.Parse(t.Cron); err != nil {
			return bad("%v", err)
		}
	case "", "manual":
		t.Type = "manual"
	default:
		return bad("The trigger must be once, interval, cron or manual")
	}
	switch v.Kind {
	case "request":
		if v.Request == nil || v.Request.RequestID == "" {
			return bad("Choose a request")
		}
	case "bulk":
		if v.Bulk == nil || v.Bulk.CollectionID == "" {
			return bad("Choose a collection")
		}
	case "loadtest":
		if v.LoadTest == nil || v.LoadTest.PresetID == "" && v.LoadTest.Target == nil {
			return bad("Choose a saved load test")
		}
	case "suite":
		if v.Suite == nil || v.Suite.SuiteID == "" {
			return bad("Choose a test")
		}
	default:
		return bad("The kind must be request, bulk, loadtest or suite")
	}
	return httpAddress("The address for notifications", v.Notify.WebhookURL)
}

func unit(u string) time.Duration {
	return map[string]time.Duration{"": time.Minute, "minutes": time.Minute, "hours": time.Hour, "days": 24 * time.Hour}[u]
}

func (v *Schedule) next(from time.Time) *time.Time {
	if !on(v.Enabled) {
		return nil
	}
	var at time.Time
	switch t := v.Trigger; t.Type {
	case "once":
		if v.State.RunCount > 0 {
			return nil
		}
		at, _ = time.Parse(time.RFC3339, t.At)
	case "interval":
		step := time.Duration(t.Every * float64(unit(t.Unit)))
		at = from.Add(step)
		start, err := time.Parse(time.RFC3339, t.StartAt)
		if v.State.LastRunAt != nil {
			at = v.State.LastRunAt.Add(step)
		} else if err == nil {
			at = start
		}
		if at.Before(from) { // keep the rhythm
			at = at.Add((from.Sub(at)/step + 1) * step)
		}
	case "cron":
		if e, err := cron.Parse(t.Cron); err == nil {
			at = e.Next(from)
		}
	}
	if at.IsZero() {
		return nil
	}
	return &at
}

func (v *Schedule) triggerText() string {
	switch t := v.Trigger; t.Type {
	case "once":
		at, _ := time.Parse(time.RFC3339, t.At)
		return "once, " + at.Local().Format("2006-01-02 15:04")
	case "interval":
		u := t.Unit
		if u == "" {
			u = "minutes"
		}
		return fmt.Sprintf("every %g %s", t.Every, u)
	case "cron":
		if e, err := cron.Parse(t.Cron); err == nil {
			return e.Describe()
		}
	}
	return "manual"
}

/* ----------------------------------------------------------------- running */

// store keeps the schedule without a new version. The caller holds mu.
func (d *scheduler) store(v *Schedule) {
	x := *v
	x.Rev, x.State.Running = 0, false
	p, err := d.s.st.Put(store.Put{Kind: "schedule", ID: v.ID, Name: v.Name, By: v.Owner, Body: body(x), Quiet: true})
	if err != nil {
		d.s.cfg.Log("cannot store a schedule: " + err.Error())
		return
	}
	v.Rev = p.Rev
}

// load reads all schedules. missed marks those that should have run while the server was off.
func (d *scheduler) load(missed bool) error {
	docs, err := d.s.st.List("schedule", "")
	if err != nil {
		return err
	}
	now := time.Now()
	d.mu.Lock()
	defer d.mu.Unlock()
	d.m = map[string]*Schedule{}
	for _, x := range docs {
		v := &Schedule{}
		if err := json.Unmarshal(x.Body, v); err != nil {
			d.s.cfg.Log("a schedule cannot be read: " + err.Error())
			continue
		}
		if v.ID, v.Rev = x.ID, x.Rev; v.check() != nil {
			v.Enabled = model.Bool(false)
		}
		if at, err := time.Parse(time.RFC3339, v.Trigger.At); missed && err == nil && on(v.Enabled) && v.Trigger.Type == "once" && v.State.RunCount == 0 && at.Before(now.Add(-time.Minute)) {
			v.Enabled, v.State.LastStatus = model.Bool(false), "missed"
			v.remember(Outcome{At: now, Status: "missed", Summary: "ApiStorm was not running at the scheduled time"})
			v.State.NextRunAt = nil
			d.store(v)
		}
		v.State.NextRunAt = v.next(now)
		d.m[v.ID] = v
	}
	return nil
}

func (v *Schedule) remember(o Outcome) {
	v.History = append([]Outcome{o}, v.History...)
	v.History = v.History[:min(len(v.History), keptOutcomes)]
}

func (d *scheduler) loop() {
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-d.s.life.Done():
			return
		case now := <-t.C:
			d.mu.Lock()
			for _, v := range d.m {
				if v.State.NextRunAt != nil && !v.State.NextRunAt.After(now) {
					d.start(v, false)
				}
			}
			d.mu.Unlock()
		}
	}
}

// start runs a schedule in the background. The caller holds mu.
func (d *scheduler) start(v *Schedule, manual bool) {
	if d.s.life.Err() != nil {
		return
	}
	now := time.Now()
	if !manual { // first, so that a slow run is not started twice
		v.State.RunCount++
		v.State.LastRunAt = &now
		v.State.NextRunAt = v.next(now.Add(time.Second))
	}
	if d.busy[v.ID] > 0 && v.Overlap != "allow" {
		v.State.LastStatus = "skipped"
		v.remember(Outcome{At: now, Status: "skipped", Summary: "The previous execution was still running", Manual: manual})
		d.store(v)
		return
	}
	d.store(v)
	d.busy[v.ID]++
	x := *v
	d.s.hub.emit("", "schedule-started", ok{"id": v.ID, "name": v.Name, "kind": v.Kind, "manual": manual})
	d.wg.Go(func() {
		o := d.s.execute(&x)
		o.At, o.Manual, o.DurationMs = now, manual, time.Since(now).Milliseconds()
		d.mu.Lock()
		d.busy[x.ID]--
		if cur := d.m[x.ID]; cur != nil { // not deleted meanwhile
			cur.State.LastStatus = o.Status
			if manual {
				cur.State.LastRunAt = &now
			}
			cur.remember(o)
			d.store(cur)
		}
		d.mu.Unlock()
		d.s.hub.emit("", "schedule-finished", struct {
			ID   string `json:"id"`
			Name string `json:"name"`
			Outcome
		}{x.ID, x.Name, o})
		d.s.notify(&x, o)
	})
}

func (s *Server) execute(v *Schedule) Outcome {
	fail := func(err error) Outcome {
		if e, isAsk := err.(*needsConfirmation); isAsk {
			return Outcome{Status: "error", Summary: e.msg + " Save the schedule again to confirm."}
		}
		return Outcome{Status: "error", Summary: hider{}.text(err.Error())}
	}
	u := &store.User{ID: v.OwnerID, Name: v.Owner, Role: store.Editor}
	if u.ID == "" {
		u.ID = local.ID
	}
	source := "schedule: " + v.Name
	b := &startRun{EnvironmentID: v.EnvironmentID, Confirmed: v.Confirmed, source: source}
	switch v.Kind {
	case "request":
		return s.executeRequest(v, u)
	case "suite":
		t := &runTest{SuiteID: v.Suite.SuiteID, Confirmed: v.Confirmed, environment: v.EnvironmentID}
		id, done, err := s.startTests(u, t)
		if err != nil {
			return fail(err)
		}
		r := <-done
		o := Outcome{Status: "failed", Summary: fmt.Sprintf("%d of %d results failed", r.Failed(), len(r.Steps)*len(r.Targets)), TestID: id}
		if r.Status == "passed" {
			o.Status = "passed"
		} else if r.Status != "failed" {
			o.Summary = r.Status + ", " + o.Summary
		}
		return o
	case "bulk":
		cfg := model.DefaultRun()
		cfg.Name, cfg.Mode, cfg.DurationSec = v.Name+" (scheduled bulk)", "vus", 0
		cfg.VUs, cfg.Iterations, cfg.ThinkTimeMs = max(1, v.Bulk.Concurrency), max(1, v.Bulk.Iterations), v.Bulk.DelayMs
		cfg.Thresholds = []model.Threshold{{Metric: "errorRate", Op: "<=", Value: v.Bulk.MaxErrorRate}}
		b.cfg, b.Target = &cfg, RunTarget{Type: "collection", CollectionID: v.Bulk.CollectionID, RequestIDs: v.Bulk.RequestIDs}
	case "loadtest":
		l := v.LoadTest
		if l.PresetID != "" {
			p, err := s.preset(l.PresetID)
			if err != nil {
				return fail(fmt.Errorf("the saved load test of this schedule was deleted"))
			}
			b.cfg, b.Target, b.TargetIDs = &p.Config, p.Target, p.TargetIDs
			if b.EnvironmentID == "" {
				b.EnvironmentID = p.EnvironmentID
			}
		} else {
			cfg, err := (&startRun{Config: l.Config}).config()
			if err != nil {
				return fail(err)
			}
			b.cfg, b.Target, b.TargetIDs = &cfg, *l.Target, l.TargetIDs
		}
		b.cfg.Name = v.Name + " (scheduled)"
	}
	l, err := s.startRuns(u, b)
	if err != nil {
		return fail(err)
	}
	o := Outcome{Status: "passed", RunID: l[0].id}
	var texts []string
	for _, x := range l {
		r := <-x.done
		if !r.Passed {
			o.Status = "failed"
		}
		text := describeRun(r)
		if len(l) > 1 {
			text = r.TargetName + ": " + text
		}
		texts = append(texts, text)
	}
	o.Summary = strings.Join(texts, "; ")
	return o
}

func describeRun(r *load.Result) string {
	out := fmt.Sprintf("%d requests, %g%% failed", r.Summary.Count, r.Summary.ErrorRate)
	if p := r.Summary.Latency.P95; p != nil {
		out += fmt.Sprintf(", p95 %g ms", *p)
	}
	if n := len(r.Thresholds); n > 0 {
		good := 0
		for _, t := range r.Thresholds {
			good += b2i(t.Pass)
		}
		out += fmt.Sprintf(", %d of %d thresholds passed", good, n)
	}
	if r.Status != "completed" {
		out = r.Status + ": " + out
	}
	return out
}

func (s *Server) executeRequest(v *Schedule, u *store.User) Outcome {
	bad := func(t string) Outcome { return Outcome{Status: "error", Summary: hider{}.text(t)} }
	col, err := s.collection(v.Request.CollectionID)
	if err != nil {
		return bad(err.Error())
	}
	var r *model.Request
	if col != nil {
		r = col.Request(v.Request.RequestID)
	}
	if r == nil {
		return bad("The request of this schedule was deleted")
	}
	t := &target{Request: r, CollectionID: col.ID, EnvironmentID: v.EnvironmentID, tag: "schedule: " + v.Name}
	if err := s.resolve(t); err != nil {
		return bad(err.Error())
	}
	ctx, cancel := context.WithTimeout(s.life, 10*time.Minute)
	defer cancel()
	res, _, err := s.sendResult(ctx, u, t)
	if err != nil {
		return bad(err.Error())
	}
	p := res.Response
	if res.Skipped || p == nil {
		return bad("The request was not sent. " + res.Err)
	}
	if p.Err != "" {
		return Outcome{Status: "failed", Summary: hider{}.text(p.Err)}
	}
	pass, own := 0, slices.ContainsFunc(r.Assertions, func(a model.Assertion) bool { return a.Type == "status" && on(a.Enabled) })
	for _, k := range res.Checks {
		pass += b2i(k.Pass || k.Skipped)
	}
	o := Outcome{Status: "passed", Summary: fmt.Sprintf("%d %s in %g ms", p.Status, p.StatusText, p.Timings.Total)}
	if len(res.Checks) > 0 {
		o.Summary += fmt.Sprintf(", %d of %d checks passed", pass, len(res.Checks))
	}
	if pass < len(res.Checks) || !own && p.Status >= 400 {
		o.Status = "failed"
	}
	return o
}

// notify sends the result to a chat. "text" is for Slack, Teams and Mattermost, "content" for Discord.
func (s *Server) notify(v *Schedule, o Outcome) {
	if v.Notify.WebhookURL == "" || o.Status == "skipped" || v.Notify.OnlyOnFailure && o.Status == "passed" {
		return
	}
	icon := "✅"
	if o.Status != "passed" {
		icon = "❌"
	}
	where := ""
	if s.cfg.Instance != "" {
		where = " (" + s.cfg.Instance + ")"
	}
	text := fmt.Sprintf("%s ApiStorm%s schedule %q %s: %s", icon, where, v.Name, o.Status, o.Summary)
	b := body(ok{"text": text, "content": text, "schedule": ok{"id": v.ID, "name": v.Name, "kind": v.Kind}, "result": o})
	q, err := http.NewRequestWithContext(s.life, "POST", v.Notify.WebhookURL, bytes.NewReader(b))
	var r *http.Response
	if err == nil {
		q.Header.Set("Content-Type", "application/json")
		r, err = (&http.Client{Timeout: 10 * time.Second}).Do(q)
	}
	if err != nil {
		s.cfg.Log(fmt.Sprintf("the notification of the schedule %q failed", v.Name)) // the error would contain the secret address
		return
	}
	defer r.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(r.Body, 1<<20))
	if r.StatusCode >= 400 {
		s.cfg.Log(fmt.Sprintf("the notification of the schedule %q was answered with status %d", v.Name, r.StatusCode))
	}
}

/* ------------------------------------------------------------------ routes */

type scheduleView struct {
	Schedule
	TriggerText string `json:"triggerText"`
}

func (s *Server) viewSchedule(v *Schedule, editor bool) scheduleView {
	x := scheduleView{*v, v.triggerText()}
	x.State.Running = s.sched.busy[v.ID] > 0
	if x.History == nil {
		x.History = []Outcome{}
	}
	if !editor && x.Notify.WebhookURL != "" { // whoever knows it can post to the chat
		x.Notify.WebhookURL = masked
	}
	return x
}

// scheduleTargets are the hosts a schedule sends to.
func (s *Server) scheduleTargets(v *Schedule) ([]*suite.Target, error) {
	var ids []string
	switch v.Kind {
	case "suite":
		d, err := s.st.Get("suite", v.Suite.SuiteID)
		if err != nil {
			return nil, model.Errf(400, "This test no longer exists")
		}
		var x Suite
		if err := json.Unmarshal(d.Body, &x); err != nil {
			return nil, err
		}
		ids = x.TargetIDs
	case "loadtest":
		if ids = v.LoadTest.TargetIDs; v.LoadTest.PresetID != "" {
			p, err := s.preset(v.LoadTest.PresetID)
			if err != nil {
				return nil, model.Errf(400, "This load test no longer exists")
			}
			ids = p.TargetIDs
		}
	}
	return s.targets(ids, nil)
}

func (s *Server) saveSchedule(c *call, v *Schedule, old *Schedule) (any, error) {
	if err := v.check(); err != nil {
		return nil, err
	}
	if on(v.Enabled) {
		t, err := s.scheduleTargets(v)
		if err != nil {
			return nil, err
		}
		if ask := s.unconfirmed(t, v.Confirmed); ask != nil {
			return nil, &needsConfirmation{"This schedule sends requests to production without asking again. Confirm it first.", ok{"confirm": ask}}
		}
	}
	d := s.sched
	d.mu.Lock()
	defer d.mu.Unlock()
	if old != nil {
		cur := d.m[old.ID]
		if cur == nil {
			return nil, store.ErrNotFound
		}
		v.ID, v.CreatedAt, v.State, v.History = cur.ID, cur.CreatedAt, cur.State, cur.History
		if v.Trigger != cur.Trigger {
			v.State.RunCount, v.State.LastRunAt = 0, nil // a changed time counts from now
		}
	} else {
		v.ID, v.CreatedAt, v.State, v.History = model.UUID(), time.Now().UTC().Format(time.RFC3339), ScheduleState{}, nil
	}
	v.OwnerID, v.Owner = c.user.ID, c.user.Name
	v.State.NextRunAt = v.next(time.Now())
	d.m[v.ID] = v
	d.store(v)
	s.hub.emit("", "schedules-changed", ok{})
	return s.viewSchedule(v, true), nil
}

func (s *Server) scheduleRoutes() {
	d := s.sched
	s.route("GET /api/schedules", store.Viewer, func(c *call) (any, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		out := []scheduleView{}
		for _, v := range d.m {
			out = append(out, s.viewSchedule(v, c.user.Can(store.Editor)))
		}
		slices.SortFunc(out, func(a, b scheduleView) int { return strings.Compare(a.CreatedAt+a.ID, b.CreatedAt+b.ID) })
		return out, nil
	})
	s.route("POST /api/schedules", store.Editor, func(c *call) (any, error) {
		v := &Schedule{}
		if err := c.read(v); err != nil {
			return nil, err
		}
		return s.saveSchedule(c, v, nil)
	})
	s.route("PUT /api/schedules/{id}", store.Editor, func(c *call) (any, error) {
		v := &Schedule{}
		if err := s.merged(c, "schedule", v); err != nil {
			return nil, err
		}
		return s.saveSchedule(c, v, &Schedule{ID: c.id()})
	})
	s.route("DELETE /api/schedules/{id}", store.Editor, func(c *call) (any, error) {
		d.mu.Lock()
		defer d.mu.Unlock()
		if err := s.drop(c, "schedule"); err != nil {
			return nil, err
		}
		delete(d.m, c.id())
		s.hub.emit("", "schedules-changed", ok{})
		return nil, nil
	})
	one := func(fn func(*Schedule)) func(*call) (any, error) {
		return func(c *call) (any, error) {
			d.mu.Lock()
			defer d.mu.Unlock()
			v := d.m[c.id()]
			if v == nil {
				return nil, store.ErrNotFound
			}
			fn(v)
			return nil, nil
		}
	}
	s.route("POST /api/schedules/{id}/run", store.Editor, one(func(v *Schedule) { d.start(v, true) }))
	s.route("DELETE /api/schedules/{id}/history", store.Editor, one(func(v *Schedule) { v.History = nil; d.store(v) }))
	s.route("POST /api/cron/preview", store.Viewer, func(c *call) (any, error) {
		var b struct{ Cron string }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		e, err := cron.Parse(b.Cron)
		if err != nil {
			return ok{"ok": false, "error": err.Error()}, nil
		}
		next := []time.Time{}
		for t := e.Next(time.Now()); !t.IsZero() && len(next) < 5; t = e.Next(t) {
			next = append(next, t)
		}
		return ok{"ok": true, "description": e.Describe(), "next": next}, nil
	})
}
