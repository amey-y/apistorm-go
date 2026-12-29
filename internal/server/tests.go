package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"apistorm/internal/contract"
	"apistorm/internal/convert"
	"apistorm/internal/diff"
	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/store"
	"apistorm/internal/suite"
)

/* --------------------------------------------------------- simple documents */

// crud registers list, create, change and delete for one kind of document. check fills in and verifies the content.
func crud[T any](s *Server, path, kind string, id func(*T) (*string, *int64), name func(*T) string, check func(*T) error) {
	decode := func(d *store.Doc) (*T, error) {
		v := new(T)
		if err := json.Unmarshal(d.Body, v); err != nil {
			return nil, err
		}
		i, rev := id(v)
		*i, *rev = d.ID, d.Rev
		return v, nil
	}
	save := func(c *call, v *T, key string) (any, error) {
		if err := check(v); err != nil {
			return nil, err
		}
		i, rev := id(v)
		base := *rev
		*i, *rev = key, 0
		d, err := s.st.Put(store.Put{Kind: kind, ID: key, Name: name(v), By: c.user.Name, Body: body(v), Rev: base})
		if err != nil {
			return nil, err
		}
		*rev = d.Rev
		s.hub.emit("", kind+"s-changed", ok{"by": c.r.Header.Get("X-Client")})
		return v, nil
	}
	s.route("GET "+path, store.Viewer, func(c *call) (any, error) {
		docs, err := s.st.List(kind, "")
		if err != nil {
			return nil, err
		}
		out := []*T{}
		for _, d := range docs {
			v, err := decode(d)
			if err != nil {
				return nil, err
			}
			if t, isTarget := any(v).(*suite.Target); isTarget && !c.user.Can(store.Editor) {
				maskVars(t.Variables)
				maskAuth(t.Auth)
				for i := range t.Headers {
					if secretName.MatchString(t.Headers[i].Key) {
						t.Headers[i].Value = masked
					}
				}
			}
			out = append(out, v)
		}
		return out, nil
	})
	s.route("POST "+path, store.Editor, func(c *call) (any, error) {
		v := new(T)
		if err := c.read(v); err != nil {
			return nil, err
		}
		_, rev := id(v)
		*rev = 0
		return save(c, v, model.UUID())
	})
	s.route("PUT "+path+"/{id}", store.Editor, func(c *call) (any, error) {
		if _, err := s.st.Get(kind, c.id()); err != nil {
			return nil, err
		}
		v := new(T)
		if err := c.read(v); err != nil {
			return nil, err
		}
		return save(c, v, c.id())
	})
	s.route("DELETE "+path+"/{id}", store.Editor, func(c *call) (any, error) {
		d, err := s.st.Get(kind, c.id())
		if err != nil {
			return nil, err
		}
		if err := s.st.Delete(kind, d.ID, nameOf(d.Body), c.user.Name, ""); err != nil {
			return nil, err
		}
		s.hub.emit("", kind+"s-changed", ok{"by": c.r.Header.Get("X-Client")})
		return nil, nil
	})
}

// Suite says what to send where, and what counts as a difference.
type Suite struct {
	ID            string          `json:"id"`
	Rev           int64           `json:"rev,omitempty"`
	Name          string          `json:"name"`
	CollectionID  string          `json:"collectionId"`
	Setup         []string        `json:"setup"`    // request ids, run once before
	Requests      []string        `json:"requests"` // empty means all others
	Cleanup       []string        `json:"cleanup"`  // run at the end in any case
	EnvironmentID string          `json:"environmentId"`
	TargetIDs     []string        `json:"targetIds"`
	Compare       string          `json:"compare"`    // "" checks only; "baseline" or "golden"
	BaselineID    string          `json:"baselineId"` // empty takes the first target
	Noise         string          `json:"noise"`
	Rules         diff.Rules      `json:"rules"`
	Rows          []*ojson.Object `json:"rows"` // the columns keep their order
	StopOnFail    bool            `json:"stopOnFail"`
	DelayMs       int             `json:"delayMs"`
	Contract      bool            `json:"contract"` // check against the API description of the collection
	Delivery      suite.Delivery  `json:"delivery"`
}

func (v *Suite) check() error {
	if v.Name = strings.TrimSpace(v.Name); v.Name == "" {
		v.Name = "Test"
	}
	if !slices.Contains([]string{"", "baseline", "golden"}, v.Compare) {
		return model.Errf(400, "compare must be empty, baseline or golden")
	}
	if v.Noise == "" {
		v.Noise = "safe"
	}
	if !slices.Contains([]string{"off", "safe", "all"}, v.Noise) {
		return model.Errf(400, "noise must be off, safe or all")
	}
	if v.DelayMs < 0 || v.DelayMs > 600_000 {
		return model.Errf(400, "The pause must be between 0 and 600000 ms")
	}
	if slices.Contains(v.Rows, nil) {
		return model.Errf(400, "Every data row must be an object")
	}
	if len(v.Rows) > 100_000 {
		return model.Errf(400, "At most 100000 data rows are possible")
	}
	if d := &v.Delivery; d.On() {
		if d.TimeoutMs < 100 || d.TimeoutMs > 3_600_000 {
			return model.Errf(400, "The time to wait for the delivery must be between 100 and 3600000 ms")
		}
		if d.CentreID != "" && strings.TrimSpace(d.Number) == "" {
			return model.Errf(400, "Say which field of the request contains the number")
		}
	}
	if err := v.Rules.Check(); err != nil {
		return model.Errf(400, "%v", err)
	}
	return nil
}

// rowMaps gives scripts real numbers, except where that would change the digits of a long id.
func rowMaps(rows []*ojson.Object) []map[string]any {
	out := make([]map[string]any, len(rows))
	for i, r := range rows {
		out[i] = make(map[string]any, r.Len())
		for _, k := range r.Keys {
			v := r.V(k)
			if n, isNumber := v.(json.Number); isNumber {
				if f, err := n.Float64(); err == nil && ojson.String(ojson.From(f)) == n.String() {
					v = f
				} else {
					v = n.String()
				}
			}
			out[i][k] = v
		}
	}
	return out
}

func checkTarget(t *suite.Target) error {
	if t.Name = strings.TrimSpace(t.Name); t.Name == "" {
		return model.Errf(400, "Enter a name for the target")
	}
	if t.URL = strings.TrimSuffix(strings.TrimSpace(t.URL), "/"); t.URL != "" && !strings.HasPrefix(t.URL, "{{") {
		if u, err := url.Parse(t.URL); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return model.Errf(400, "The address must start with http:// or https://")
		}
	}
	if t.URL == "" && t.EnvironmentID == "" && len(t.Variables) == 0 {
		return model.Errf(400, "Enter an address, or choose an environment that contains it")
	}
	return nil
}

func (s *Server) testRoutes() {
	crud(s, "/api/targets", "target", func(t *suite.Target) (*string, *int64) { return &t.ID, &t.Rev }, func(t *suite.Target) string { return t.Name }, checkTarget)
	crud(s, "/api/suites", "suite", func(v *Suite) (*string, *int64) { return &v.ID, &v.Rev }, func(v *Suite) string { return v.Name }, (*Suite).check)

	s.route("GET /api/collections/{id}/spec", store.Viewer, s.getSpec)
	s.route("PUT /api/collections/{id}/spec", store.Editor, s.putSpec)
	s.route("DELETE /api/collections/{id}/spec", store.Editor, func(c *call) (any, error) {
		return nil, s.st.Delete("spec", c.id(), "API description", c.user.Name, "")
	})

	s.route("POST /api/tests/run", store.Editor, s.runTests)
	s.route("POST /api/tests/negative", store.Editor, s.negativeTests)
	s.route("GET /api/tests", store.Viewer, s.listTests)
	s.route("DELETE /api/tests", store.Editor, func(c *call) (any, error) {
		n, err := s.st.DeleteEntries(store.Prune{Kind: "test", All: true})
		s.hub.emit("", "tests-changed", ok{})
		return ok{"deleted": n}, err
	})
	s.route("GET /api/tests/{id}", store.Viewer, func(c *call) (any, error) {
		r, err := s.testResult(c)
		if err == nil && !c.user.Can(store.Editor) {
			s.maskResult(r)
		}
		return r, err
	})
	s.route("DELETE /api/tests/{id}", store.Editor, func(c *call) (any, error) {
		if s.job(c.id()) != nil {
			return nil, model.Errf(409, "Stop the test first")
		}
		_, err := s.st.DeleteEntries(store.Prune{Kind: "test", ID: c.id()})
		s.hub.emit("", "tests-changed", ok{})
		return nil, err
	})
	s.route("POST /api/tests/{id}/stop", store.Editor, func(c *call) (any, error) {
		j := s.job(c.id())
		if j == nil {
			return nil, model.Errf(404, "This test is not running")
		}
		j.cancel()
		return nil, nil
	})
	s.route("POST /api/tests/{id}/keep", store.Editor, func(c *call) (any, error) {
		var b struct{ Keep bool }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		err := s.st.SetKeep("test", c.id(), b.Keep)
		s.hub.emit("", "tests-changed", ok{})
		return nil, err
	})
	s.route("GET /api/tests/{id}/export", store.Viewer, s.exportTest)
	s.route("GET /api/tests/{id}/bug", store.Viewer, s.bugReport)
	s.route("GET /api/golden", store.Viewer, s.listGolden)
	s.route("POST /api/golden", store.Editor, s.saveGolden)
	s.route("DELETE /api/golden", store.Editor, s.deleteGolden)
}

/* -------------------------------------------------------- API description */

func (s *Server) contractOf(collection string) (*contract.Contract, error) {
	d, err := s.st.Get("spec", collection)
	if err != nil {
		return nil, err
	}
	v, err := ojson.Parse(d.Body)
	if err != nil {
		return nil, err
	}
	return contract.New(v)
}

func (s *Server) getSpec(c *call) (any, error) {
	k, err := s.contractOf(c.id())
	if errors.Is(err, store.ErrNotFound) {
		return ok{"spec": nil}, nil
	} else if err != nil {
		return nil, err
	}
	return ok{"spec": k.Coverage()}, nil
}

func (s *Server) putSpec(c *call) (any, error) {
	var b struct{ Text, URL string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if _, err := s.st.Get("collection", c.id()); err != nil {
		return nil, err
	}
	if b.URL != "" {
		var err error
		if b.Text, _, err = convert.Fetch(b.URL); err != nil {
			return nil, err
		}
	}
	v, _, err := convert.ParseStructured(b.Text)
	if err != nil {
		return nil, err
	}
	k, err := contract.New(v)
	if err != nil {
		return nil, model.Errf(400, "%v", err)
	}
	if _, err := s.st.Put(store.Put{Kind: "spec", ID: c.id(), Name: "API description", By: c.user.Name, Body: []byte(ojson.Compact(v))}); err != nil {
		return nil, err
	}
	return ok{"spec": k.Coverage()}, nil
}

/* ---------------------------------------------------------------- running */

type job struct {
	mu     sync.Mutex
	result *suite.Result
	cancel context.CancelFunc
}

type jobs struct {
	mu sync.Mutex
	m  map[string]*job
	wg sync.WaitGroup
}

func (s *Server) job(id string) *job {
	s.jobs.mu.Lock()
	defer s.jobs.mu.Unlock()
	return s.jobs.m[id]
}

type runTest struct {
	Suite
	SuiteID   string         `json:"suiteId"`
	Request   *model.Request `json:"request"`   // one request from an open tab, saved or not
	Confirmed []string       `json:"confirmed"` // production targets the user agreed to

	adhoc

	environment string // of a schedule, instead of the one of the suite
}

type compareRules struct {
	Rules diff.Rules `json:"rules"`
}

// plan collects everything a run needs, so that later edits do not change a running test.
func (s *Server) plan(b *runTest) (*suite.Plan, error) {
	if b.SuiteID != "" {
		d, err := s.st.Get("suite", b.SuiteID)
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(d.Body, &b.Suite); err != nil {
			return nil, err
		}
		if b.environment != "" {
			b.EnvironmentID = b.environment
		}
	}
	if err := b.Suite.check(); err != nil {
		return nil, err
	}
	t := &target{Request: b.Request, CollectionID: b.CollectionID, EnvironmentID: b.EnvironmentID, adhoc: b.adhoc}
	if err := s.surroundings(t); err != nil {
		return nil, err
	}
	p := &suite.Plan{Name: b.Name, Collection: t.col, Globals: t.glob.Variables, Rows: rowMaps(b.Rows), Baseline: -1, Noise: b.Noise, StopFail: b.StopOnFail, Delay: time.Duration(b.DelayMs) * time.Millisecond,
		CallbackBase: s.callbackBase(t.set), Tokens: s.tokens, ScriptTimeout: time.Duration(t.set.ScriptTimeoutMs) * time.Millisecond}
	add := func(r *model.Request, phase string) error {
		if r == nil {
			return model.Errf(400, "A request of this test was deleted. Edit the test.")
		}
		if !r.IsHTTP() {
			return nil
		}
		var own compareRules
		if len(r.Compare) > 0 {
			if err := json.Unmarshal(r.Compare, &own); err != nil {
				return model.Errf(400, "The comparison rules of %q are damaged", r.Name)
			}
			if err := own.Rules.Check(); err != nil {
				return model.Errf(400, "%s: %v", r.Name, err)
			}
		}
		p.Cases = append(p.Cases, suite.Case{Request: r, Phase: phase, Rules: b.Rules.With(own.Rules)})
		return nil
	}
	if b.Request != nil {
		if b.Name == "Test" {
			p.Name = b.Request.Name
		}
		if err := add(b.Request, "test"); err != nil {
			return nil, err
		}
	} else {
		if t.col == nil {
			return nil, model.Errf(400, "Choose a collection")
		}
		if b.Name == "Test" {
			p.Name = t.col.Name
		}
		ids := b.Requests
		if len(ids) == 0 {
			for _, r := range t.col.Requests {
				if !slices.Contains(b.Setup, r.ID) && !slices.Contains(b.Cleanup, r.ID) {
					ids = append(ids, r.ID)
				}
			}
		}
		for _, x := range []struct {
			ids   []string
			phase string
		}{{b.Setup, "setup"}, {ids, "test"}, {b.Cleanup, "cleanup"}} {
			for _, id := range x.ids {
				if err := add(t.col.Request(id), x.phase); err != nil {
					return nil, err
				}
			}
		}
	}
	if len(p.Cases) == 0 {
		return nil, model.Errf(400, "There is no HTTP request to send")
	}
	var err error
	if p.Delivery, p.Tracker = b.Delivery, s.rcv.hub; p.Delivery.CentreID != "" {
		if p.Arrived, err = s.smpp.arrivals(p.Delivery.CentreID); err != nil {
			return nil, err
		}
	}
	if p.Targets, err = s.allTargets(b.TargetIDs, &b.adhoc, t.env); err != nil {
		return nil, err
	}
	for i, x := range p.Targets {
		if x.ID == b.BaselineID || b.BaselineID == "" && i == 0 {
			p.Baseline = i
		}
	}
	if len(p.Targets) == 0 {
		x := &suite.Target{Name: "No environment", Env: t.env}
		if t.env != nil {
			x.Name = t.env.Name
		}
		p.Targets = []*suite.Target{x}
	}
	switch b.Compare {
	case "baseline":
		if len(p.Targets) < 2 {
			return nil, model.Errf(400, "Choose at least two targets to compare")
		}
		if p.Baseline < 0 {
			return nil, model.Errf(400, "The baseline must be one of the targets")
		}
	case "golden":
		p.Baseline = -1
		var err error
		if p.Golden, err = s.golden(p); err != nil {
			return nil, err
		}
	default:
		p.Baseline = -1
	}
	return p, nil
}

func (s *Server) runTests(c *call) (any, error) {
	b := &runTest{}
	if err := c.read(b); err != nil {
		return nil, err
	}
	id, _, err := s.startTests(c.user, b)
	return ok{"id": id, "name": b.Name}, err
}

// startTests starts a test in the background. The result can be read from the channel.
func (s *Server) startTests(u *store.User, b *runTest) (string, <-chan *suite.Result, error) {
	p, err := s.plan(b)
	if err != nil {
		return "", nil, err
	}
	if ask := s.unconfirmed(p.Targets, b.Confirmed); ask != nil {
		changing := 0
		for _, x := range p.Cases {
			if m := x.Request.Method; m != "GET" && m != "HEAD" && m != "OPTIONS" {
				changing++
			}
		}
		rows := max(len(p.Rows), 1)
		return "", nil, &needsConfirmation{"This sends requests to production. Confirm it first.", ok{"confirm": ask, "requests": len(p.Cases) * rows, "changing": changing * rows}}
	}
	set, err := s.settings()
	if err != nil {
		return "", nil, err
	}
	var k *contract.Contract
	if b.Contract {
		if k, err = s.contractOf(b.CollectionID); errors.Is(err, store.ErrNotFound) {
			return "", nil, model.Errf(400, "Add the API description (OpenAPI) of this collection first")
		} else if err != nil {
			return "", nil, err
		}
		p.Contract = func(_ *model.Request, q *engine.Prepared, r *engine.Response) []string {
			ct, _ := r.Header("content-type")
			return k.Check(q.Method, q.URL, r.Status, ct, r.Body)
		}
	}
	id := model.UUID()
	ctx, cancel := context.WithCancel(s.life)
	j := &job{cancel: cancel, result: &suite.Result{ID: id, Name: p.Name, By: u.Name, SuiteID: b.SuiteID, Status: "running", StartedAt: time.Now(), Baseline: p.Baseline, Golden: p.Golden != nil, Steps: []*suite.Step{}}}
	for _, t := range p.Targets {
		j.result.Targets = append(j.result.Targets, &suite.TargetInfo{ID: t.ID, Name: t.Name, Group: t.Group, URL: t.URL, Production: t.Production, Color: t.Color})
	}
	s.jobs.mu.Lock()
	if len(s.jobs.m) >= set.MaxConcurrentRuns {
		s.jobs.mu.Unlock()
		cancel()
		return "", nil, model.Errf(429, "%d tests are already running (the limit can be changed in Settings)", len(s.jobs.m))
	}
	s.jobs.m[id] = j
	s.jobs.wg.Add(1)
	s.jobs.mu.Unlock()
	p.OnStep = func(st *suite.Step) {
		j.mu.Lock()
		j.result.Steps = append(j.result.Steps, st)
		for i, x := range st.Cells {
			switch t := j.result.Targets[i]; x.Verdict {
			case suite.Pass:
				t.Passed++
			case suite.Fail:
				t.Failed++
			default:
				t.Skipped++
			}
		}
		j.mu.Unlock()
		s.hub.emit("", "test-step", ok{"id": id, "step": slim(st)})
	}
	owner, by, done := u.ID, u.Name, make(chan *suite.Result, 1)
	s.hub.emit("", "test-started", ok{"id": id, "name": p.Name, "by": by})
	go func() {
		defer s.jobs.wg.Done()
		defer cancel()
		r := suite.Run(ctx, *p)
		r.ID, r.By, r.SuiteID = id, by, b.SuiteID
		if k != nil {
			r.Coverage = k.Coverage()
		}
		if err := s.saveResult(owner, r); err != nil {
			s.cfg.Log("cannot store the test result: " + err.Error())
		}
		s.jobs.mu.Lock()
		delete(s.jobs.m, id)
		s.jobs.mu.Unlock()
		s.tested.add(r)
		s.hub.emit("", "test-finished", summaryOf(r))
		done <- r
	}()
	b.Name = p.Name
	return id, done, nil
}

// slim is a step without contents, for the live view.
func slim(st *suite.Step) *suite.Step {
	x := *st
	x.URL = "" // may contain credentials, and viewers get this too
	x.Cells = make([]*suite.Cell, len(st.Cells))
	for i, c := range st.Cells {
		x.Cells[i] = &suite.Cell{Verdict: c.Verdict, Status: c.Status, StatusText: c.StatusText, Error: hider{}.text(c.Error), TimeMs: c.TimeMs, Checks: []engine.Check{}, Delivery: c.Delivery.Slim()}
		if c.Diff != nil {
			x.Cells[i].Diff = &diff.Result{Count: c.Diff.Count, Differences: []diff.Difference{}}
		}
	}
	return &x
}

func summaryOf(r *suite.Result) *suite.Result {
	x := *r
	x.Steps, x.Coverage = []*suite.Step{}, nil
	x.Total = max(r.Total, len(r.Steps))
	return &x
}

const maxResult = 40 << 20

func (s *Server) saveResult(owner string, r *suite.Result) error {
	size := 0
	for _, st := range r.Steps {
		for _, c := range st.Cells {
			size += len(c.Body)
		}
	}
	// very long tests keep the replies of failed requests first
	for _, verdict := range []string{suite.Pass, suite.Skipped, suite.Fail} {
		for _, st := range r.Steps {
			for _, c := range st.Cells {
				if size > maxResult && c.Verdict == verdict && len(c.Body) > 1000 {
					size -= len(c.Body)
					c.Body, c.Encoding, c.Cut = "", "", true
				}
			}
		}
	}
	return s.st.AddEntry(store.Entry{Kind: "test", ID: r.ID, Owner: owner, Body: body(summaryOf(r)), Detail: body(r)})
}

func (s *Server) listTests(*call) (any, error) {
	list, err := s.st.Entries("test", "", 1000)
	if err != nil {
		return nil, err
	}
	type item struct {
		*suite.Result
		Keep bool `json:"keep"`
	}
	out := []item{}
	for _, e := range list {
		r := &suite.Result{}
		if err := json.Unmarshal(e.Body, r); err != nil {
			return nil, err
		}
		out = append(out, item{r, e.Keep})
	}
	active := []*suite.Result{}
	s.jobs.mu.Lock()
	for _, j := range s.jobs.m {
		j.mu.Lock()
		active = append(active, summaryOf(j.result))
		j.mu.Unlock()
	}
	s.jobs.mu.Unlock()
	slices.SortFunc(active, func(a, b *suite.Result) int { return b.StartedAt.Compare(a.StartedAt) })
	return ok{"active": active, "tests": out}, nil
}

func (s *Server) testResult(c *call) (*suite.Result, error) {
	if j := s.job(c.id()); j != nil {
		j.mu.Lock()
		raw := body(j.result) // a copy, because the test goes on
		j.mu.Unlock()
		r := &suite.Result{}
		return r, json.Unmarshal(raw, r)
	}
	e, err := s.st.Entry("test", c.id())
	if err != nil {
		return nil, err
	}
	r := &suite.Result{}
	return r, json.Unmarshal(e.Detail, r)
}

func (s *Server) exportTest(c *call) (any, error) {
	r, err := s.testResult(c)
	if err != nil {
		return nil, err
	}
	s.maskResult(r) // reports are passed on to others
	name := fmt.Sprintf("test-%s-%s", r.Name, r.StartedAt.Format("2006-01-02-1504"))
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
	}
	c.download(name+".json", "application/json", ojson.Pretty(r))
	return nil, nil
}

/* ---------------------------------------------------------- hiding secrets */

var (
	secretName  = regexp.MustCompile(`(?i)authorization|cookie|token|secret|passw|pwd|api[-_]?key|signature|credential|^auth$`)
	secretField = regexp.MustCompile(`(?i)("[^"]*(?:token|secret|passw|pwd|api[-_]?key|credential)[^"]*"\s*:\s*)("(?:[^"\\]|\\.)*"|[\w.+-]+)`)
	// the same inside a text that contains JSON, for example an echoed body
	secretInner = regexp.MustCompile(`(?i)(\\"[^"\\]*(?:token|secret|passw|pwd|api[-_]?key|credential)[^"\\]*\\"\s*:\s*)(\\"(?:[^"\\]|\\\\\\?.)*\\"|[\w.+-]+)`)
	secretParam = regexp.MustCompile(`(?i)((?:^|[?&])[^=&?#\s]*(?:token|secret|passw|pwd|api[-_]?key|signature|credential|auth)[^=&?#\s]*=)([^&#\s]+)`)
)

// hider replaces credentials: by name in headers, addresses and bodies, and by value for all variables marked as secret.
type hider struct{ *strings.Replacer }

func (s *Server) hider() (hider, error) {
	var vals []string
	add := func(l []model.KV) {
		for _, v := range l {
			if len(v.Value) >= 4 && (v.Secret || secretName.MatchString(v.Key)) {
				vals = append(vals, string(v.Value))
			}
		}
	}
	envs, err := s.environments()
	if err != nil {
		return hider{}, err
	}
	for _, e := range envs {
		add(e.Variables)
	}
	g, err := s.globals()
	if err != nil {
		return hider{}, err
	}
	add(g.Variables)
	cols, err := s.st.List("collection", "")
	if err != nil {
		return hider{}, err
	}
	for _, d := range cols {
		if x, err := collectionOf(d); err == nil {
			add(x.Variables)
		}
	}
	targets, err := s.st.List("target", "")
	if err != nil {
		return hider{}, err
	}
	for _, d := range targets {
		t := &suite.Target{}
		if json.Unmarshal(d.Body, t) == nil {
			add(t.Variables)
		}
	}
	slices.SortFunc(vals, func(a, b string) int { return len(b) - len(a) }) // longer ones first
	var pairs []string
	for _, v := range vals {
		pairs = append(pairs, v, masked)
		if e := url.QueryEscape(v); e != v {
			pairs = append(pairs, e, masked)
		}
	}
	return hider{strings.NewReplacer(pairs...)}, nil
}

func (h hider) text(t string) string {
	if h.Replacer != nil {
		t = h.Replace(t)
	}
	t = secretField.ReplaceAllString(t, `${1}"`+masked+`"`)
	t = secretInner.ReplaceAllString(t, `${1}\"`+masked+`\"`)
	return secretParam.ReplaceAllString(t, "${1}"+masked)
}

func (h hider) headers(l []engine.Header) {
	for i := range l {
		if secretName.MatchString(l[i][0]) {
			l[i][1] = masked
		} else {
			l[i][1] = h.text(l[i][1])
		}
	}
}

func (h hider) any(v any) any {
	if t, isText := v.(string); isText {
		return h.text(t)
	} else if v == nil {
		return nil
	}
	out, err := ojson.Parse([]byte(h.text(ojson.Compact(ojson.From(v)))))
	if err != nil {
		return masked
	}
	return out
}

func (s *Server) maskResult(r *suite.Result) {
	h, err := s.hider()
	for _, st := range r.Steps {
		st.URL = h.text(st.URL)
		for _, c := range st.Cells {
			if err != nil { // rather show nothing than a secret
				c.Sent, c.Headers, c.Body, c.Extracted, c.Diff = nil, nil, "", nil, nil
				continue
			}
			h.cell(c)
		}
	}
}

func (h hider) cell(c *suite.Cell) {
	if c.Sent != nil {
		c.Sent.URL, c.Sent.Body = h.text(c.Sent.URL), h.text(c.Sent.Body)
		h.headers(c.Sent.Headers)
	}
	h.headers(c.Headers)
	if c.Encoding == "" {
		c.Body = h.text(c.Body)
	}
	c.Error = h.text(c.Error)
	for k, v := range c.Extracted {
		if c.Extracted[k] = h.text(v); secretName.MatchString(k) {
			c.Extracted[k] = masked
		}
	}
	for i := range c.Checks {
		c.Checks[i].Actual, c.Checks[i].Error, c.Checks[i].Name = h.any(c.Checks[i].Actual), h.text(c.Checks[i].Error), h.text(c.Checks[i].Name)
	}
	if c.Diff != nil {
		for i := range c.Diff.Differences {
			d := &c.Diff.Differences[i]
			if d.Want, d.Got = h.any(d.Want), h.any(d.Got); secretName.MatchString(d.Path[strings.LastIndexAny(d.Path, ".[")+1:]) {
				d.Want, d.Got = masked, masked
			}
		}
	}
}

// bugReport describes one result as Markdown for a ticket, without credentials.
func (s *Server) bugReport(c *call) (any, error) {
	r, err := s.testResult(c)
	if err != nil {
		return nil, err
	}
	n, _ := strconv.Atoi(c.query("step"))
	i, err := strconv.Atoi(c.query("target"))
	if n < 1 || n > len(r.Steps) || err != nil || i < 0 || i >= len(r.Targets) {
		return nil, model.Errf(404, "There is no such result")
	}
	st := r.Steps[n-1]
	s.maskResult(&suite.Result{Steps: []*suite.Step{st}})
	x := st.Cells[i]
	var b strings.Builder
	w := func(f string, a ...any) { fmt.Fprintf(&b, f+"\n", a...) }
	block := func(lang, text string) {
		fence := "```"
		for strings.Contains(text, fence) {
			fence += "`"
		}
		if v, err := ojson.Parse([]byte(text)); err == nil {
			lang, text = "json", ojson.Pretty(v)
		}
		w("%s%s\n%s\n%s", fence, lang, strings.TrimRight(text, "\n"), fence)
	}
	w("## %s fails on %s\n", st.Label(), r.Targets[i].Name)
	if x.Verdict != suite.Fail {
		b.Reset()
		w("## %s on %s: %s\n", st.Label(), r.Targets[i].Name, x.Verdict)
	}
	w("- Time: %s", r.StartedAt.Format("2006-01-02 15:04:05 MST"))
	if x.Status > 0 {
		w("- Status: %d %s, %.0f ms", x.Status, x.StatusText, x.TimeMs)
	}
	if r.Baseline >= 0 && r.Baseline != i {
		w("- Compared with: %s", r.Targets[r.Baseline].Name)
	} else if r.Golden {
		w("- Compared with: saved reply")
	}
	if why := x.Reasons(); len(why) > 0 {
		w("\n### What is wrong\n")
		for _, l := range why {
			w("- %s", l)
		}
	}
	if x.Sent != nil {
		p := &engine.Prepared{Method: x.Sent.Method, URL: x.Sent.URL, Headers: x.Sent.Headers, Body: []byte(x.Sent.Body)}
		w("\n### Steps to reproduce\n")
		w("```bash\n%s\n```", convert.ToCurl(p, false, false))
	}
	if x.Body != "" && x.Encoding == "" {
		w("\n### Actual response\n")
		block("", x.Body)
	}
	if r.Baseline >= 0 && r.Baseline != i {
		if e := st.Cells[r.Baseline]; e.Body != "" && e.Encoding == "" {
			w("\n### Response of %s (status %d)\n", r.Targets[r.Baseline].Name, e.Status)
			block("", e.Body)
		}
	}
	return ok{"markdown": b.String()}, nil
}

/* ---------------------------------------------------------- saved replies */

type golden struct {
	Name      string      `json:"name"`
	RequestID string      `json:"requestId"`
	Row       int         `json:"row"`
	From      string      `json:"from"`
	Status    int         `json:"status"`
	Type      string      `json:"contentType"`
	Headers   [][2]string `json:"headers"`
	Body      []byte      `json:"body"`
	TimeMs    float64     `json:"timeMs"`
}

func (s *Server) golden(p *suite.Plan) (map[string]diff.Reply, error) {
	out := map[string]diff.Reply{}
	rows := []int{0}
	for i := range p.Rows {
		rows = append(rows, i+1)
	}
	for _, c := range p.Cases {
		for _, row := range rows {
			k := suite.GoldenKey(c.Request.ID, row)
			d, err := s.st.Get("golden", k)
			if errors.Is(err, store.ErrNotFound) {
				continue
			} else if err != nil {
				return nil, err
			}
			var g golden
			if err := json.Unmarshal(d.Body, &g); err != nil {
				return nil, err
			}
			out[k] = diff.Reply{Status: g.Status, ContentType: g.Type, Headers: g.Headers, Body: g.Body, TimeMs: g.TimeMs}
		}
	}
	if len(out) == 0 {
		return nil, model.Errf(400, "No replies were saved yet. Run the test once without comparison and choose \"Save replies as expected\".")
	}
	return out, nil
}

// saveGolden keeps the replies of one target as the expected ones. steps limits it to some requests.
func (s *Server) saveGolden(c *call) (any, error) {
	var b struct {
		TestID string
		Target int
		Steps  []int
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	c.r.SetPathValue("id", b.TestID)
	r, err := s.testResult(c)
	if err != nil {
		return nil, err
	}
	if b.Target < 0 || b.Target >= len(r.Targets) {
		return nil, model.Errf(400, "There is no such target")
	}
	var puts []store.Put
	skipped := 0
	for _, st := range r.Steps {
		if st.Phase != "test" || len(b.Steps) > 0 && !slices.Contains(b.Steps, st.N) {
			continue
		}
		x := st.Cells[b.Target]
		v, complete := x.Reply()
		if !complete || x.Verdict == suite.Skipped {
			skipped++
			continue
		}
		puts = append(puts, store.Put{Kind: "golden", ID: suite.GoldenKey(st.RequestID, st.Row), Name: st.Label(), By: c.user.Name,
			Body: body(golden{Name: st.Label(), RequestID: st.RequestID, Row: st.Row, From: r.Targets[b.Target].Name, Status: v.Status, Type: v.ContentType, Headers: v.Headers, Body: v.Body, TimeMs: math.Round(v.TimeMs*100) / 100})})
	}
	if len(puts) == 0 {
		return nil, model.Errf(400, "There is no complete reply to save")
	}
	_, err = s.st.PutAll(puts)
	return ok{"saved": len(puts), "skipped": skipped}, err
}

func (s *Server) listGolden(c *call) (any, error) {
	docs, err := s.st.List("golden", "")
	if err != nil {
		return nil, err
	}
	out := []ok{}
	for _, d := range docs {
		var g golden
		if err := json.Unmarshal(d.Body, &g); err != nil {
			return nil, err
		}
		out = append(out, ok{"id": d.ID, "requestId": g.RequestID, "row": g.Row, "name": g.Name, "from": g.From, "status": g.Status, "size": len(g.Body), "at": d.At, "by": d.By})
	}
	return out, nil
}

func (s *Server) deleteGolden(c *call) (any, error) {
	var b struct{ IDs []string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	for _, id := range b.IDs {
		if err := s.st.Delete("golden", id, "Saved reply", c.user.Name, ""); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
	}
	return ok{"deleted": len(b.IDs)}, nil
}
