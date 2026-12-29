// Package suite sends requests to one or several targets, checks the replies and compares them.
// A comparison of hosts, a regression test and a data-driven test are all the same kind of run.
package suite

import (
	"context"
	"encoding/base64"
	"fmt"
	"maps"
	"regexp"
	"strings"
	"sync"
	"time"

	"apistorm/internal/diff"
	"apistorm/internal/engine"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/tmpl"
)

// Target is one place to send to: a host, a version or a variation of the application.
type Target struct {
	ID            string     `json:"id"`
	Rev           int64      `json:"rev,omitempty"`
	Name          string     `json:"name"`
	Group         string     `json:"group"`
	URL           string     `json:"url"`           // replaces the leading {{variable}} or scheme://host of a request
	EnvironmentID string     `json:"environmentId"` // credentials and other values of this target
	Variables     []model.KV `json:"variables"`     // win over the environment
	Headers       []model.KV `json:"headers"`       // added to every request
	Auth          model.Auth `json:"auth,omitempty"`
	Production    bool       `json:"production"`
	Insecure      bool       `json:"insecure"`
	Color         string     `json:"color,omitempty"`
	SystemID      string     `json:"systemId,omitempty"` // account this host uses at the simulated message centre

	Env *model.Environment `json:"-"`
}

type Case struct {
	Request *model.Request
	Phase   string // setup, test or cleanup
	Rules   diff.Rules
}

type Plan struct {
	Name       string
	Collection *model.Collection
	Globals    []model.KV
	Cases      []Case
	Rows       []map[string]any
	Targets    []*Target
	Baseline   int // index of the target the others are compared with; -1 compares nothing
	// Golden replies are saved earlier and used instead of a baseline target. The key is GoldenKey.
	Golden   map[string]diff.Reply
	Noise    string // call the baseline twice to find fields that change by themselves: off, safe (only GET and HEAD) or all
	StopFail bool
	Delay    time.Duration
	Contract func(r *model.Request, p *engine.Prepared, res *engine.Response) []string // checks against an API description

	CallbackBase  func(string) string
	Tokens        *engine.Tokens
	ScriptTimeout time.Duration
	OnStep        func(s *Step)

	Delivery Delivery
	Tracker  load.Tracker
	// Arrived waits for a message at the simulated message centre. It returns nil when ctx ends first.
	Arrived func(ctx context.Context, since time.Time, systemID, number, text string) *Arrival
}

func GoldenKey(requestID string, row int) string { return fmt.Sprintf("%s#%d", requestID, row) }

const (
	Pass    = "pass"
	Fail    = "fail"
	Skipped = "skipped"
)

// Cell is what one target answered to one request.
type Cell struct {
	Verdict     string            `json:"verdict"`
	Status      int               `json:"status"`
	StatusText  string            `json:"statusText,omitempty"`
	Error       string            `json:"error,omitempty"`
	TimeMs      float64           `json:"timeMs"`
	Size        int64             `json:"size"`
	Checks      []engine.Check    `json:"checks,omitempty"`
	Contract    []string          `json:"contract,omitempty"`
	Diff        *diff.Result      `json:"diff,omitempty"`
	Extracted   map[string]string `json:"extracted,omitempty"`
	Sent        *Sent             `json:"sent,omitempty"`
	Headers     []engine.Header   `json:"headers,omitempty"`
	ContentType string            `json:"contentType,omitempty"`
	Body        string            `json:"body"`
	Encoding    string            `json:"encoding,omitempty"` // base64 for binary bodies
	Cut         bool              `json:"cut,omitempty"`      // the body was too large to keep
	Delivery    *Delivered        `json:"delivery,omitempty"`

	reply  diff.Reply
	sentAt time.Time
}

type Sent struct {
	Method  string          `json:"method"`
	URL     string          `json:"url"`
	Headers []engine.Header `json:"headers,omitempty"`
	Body    string          `json:"body,omitempty"`
}

// Step is one request sent to all targets.
type Step struct {
	N         int         `json:"n"`
	RequestID string      `json:"requestId"`
	Name      string      `json:"name"`
	Folder    string      `json:"folder,omitempty"`
	Method    string      `json:"method"`
	URL       string      `json:"url"`
	Phase     string      `json:"phase"`
	Row       int         `json:"row"` // 0 without data, else the row number
	Rules     *diff.Rules `json:"rules,omitempty"`
	Noise     *diff.Rules `json:"noise,omitempty"` // found by calling the baseline twice
	Cells     []*Cell     `json:"cells"`
}

type TargetInfo struct {
	ID         string  `json:"id"`
	Name       string  `json:"name"`
	Group      string  `json:"group,omitempty"`
	URL        string  `json:"url,omitempty"`
	Production bool    `json:"production,omitempty"`
	Color      string  `json:"color,omitempty"`
	Passed     int     `json:"passed"`
	Failed     int     `json:"failed"`
	Skipped    int     `json:"skipped"`
	AvgMs      float64 `json:"avgMs"`
}

type Result struct {
	ID         string        `json:"id"`
	Name       string        `json:"name"`
	By         string        `json:"by,omitempty"`
	SuiteID    string        `json:"suiteId,omitempty"`
	Status     string        `json:"status"` // running, passed, failed or stopped
	StartedAt  time.Time     `json:"startedAt"`
	DurationMs int64         `json:"durationMs"`
	Baseline   int           `json:"baseline"`
	Golden     bool          `json:"golden,omitempty"`
	Total      int           `json:"total"` // steps planned
	Targets    []*TargetInfo `json:"targets"`
	Steps      []*Step       `json:"steps"`
	Coverage   any           `json:"coverage,omitempty"`
}

func (r *Result) Failed() (n int) {
	for _, t := range r.Targets {
		n += t.Failed
	}
	return n
}

var leading = regexp.MustCompile(`^(\{\{[^{}]+\}\}|(?i:https?)://[^/?#]+|[^/?#]+)`)

func (t *Target) apply(r *model.Request, col *model.Collection) *model.Request {
	x := r.Clone()
	if u := strings.TrimSuffix(strings.TrimSpace(t.URL), "/"); u != "" {
		x.URL = u + leading.ReplaceAllString(strings.TrimSpace(x.URL), "")
	}
	for _, h := range model.Enabled(t.Headers) {
		x.Headers = append(x.Headers, h)
	}
	if t.Auth != nil && t.Auth.Type() != "none" && engine.EffectiveAuth(r, col).Type() != "none" {
		x.Auth = t.Auth
	}
	x.Settings.Insecure = x.Settings.Insecure || t.Insecure
	return x
}

// Prepare returns the requests and variables for this target, for load tests.
func (t *Target) Prepare(reqs []*model.Request, col *model.Collection) ([]*model.Request, *model.Environment) {
	var out []*model.Request
	for _, r := range reqs {
		out = append(out, t.apply(r, col))
	}
	e := &model.Environment{Name: t.Name}
	if t.Env != nil {
		e.ID, e.Name = t.Env.ID, t.Env.Name
		e.Variables = append(e.Variables, t.Env.Variables...)
	}
	e.Variables = append(e.Variables, t.Variables...) // the last one wins
	return out, e
}

const keepBody = 256 << 10

// Run works through the plan. It returns when everything is done or the context ends; cleanup requests run in both cases.
func Run(ctx context.Context, p Plan) *Result {
	res := &Result{Name: p.Name, Status: "running", StartedAt: time.Now(), Baseline: p.Baseline, Golden: p.Golden != nil, Steps: []*Step{}}
	runners := make([]*runner, len(p.Targets))
	for i, t := range p.Targets {
		res.Targets = append(res.Targets, &TargetInfo{ID: t.ID, Name: t.Name, Group: t.Group, URL: t.URL, Production: t.Production, Color: t.Color})
		sc := engine.NewScopes(t.Env, p.Collection, p.Globals)
		maps.Copy(sc.Env, model.Vars(t.Variables))
		runners[i] = &runner{p: &p, t: t, scopes: sc, box: engine.NewSandbox()}
	}
	var phases [3][]Case
	for _, c := range p.Cases {
		switch c.Phase {
		case "setup":
			phases[0] = append(phases[0], c)
		case "cleanup":
			phases[2] = append(phases[2], c)
		default:
			phases[1] = append(phases[1], c)
		}
	}
	rows := p.Rows
	if len(rows) == 0 {
		rows = []map[string]any{nil}
	}
	res.Total = len(phases[0]) + len(phases[1])*len(rows) + len(phases[2])
	stopped := false
	do := func(ctx context.Context, c Case, row int, data map[string]any) bool {
		if len(res.Steps) > 0 && p.Delay > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(p.Delay):
			}
		}
		if ctx.Err() != nil {
			return false
		}
		s := p.step(ctx, c, runners, row, data)
		s.N = len(res.Steps) + 1
		res.Steps = append(res.Steps, s)
		good := true
		for i, cell := range s.Cells {
			t := res.Targets[i]
			switch cell.Verdict {
			case Pass:
				t.Passed++
			case Fail:
				t.Failed++
				good = false
			default:
				t.Skipped++
			}
		}
		if p.OnStep != nil {
			p.OnStep(s)
		}
		return good
	}
	ready := true
	for _, c := range phases[0] {
		if !do(ctx, c, 0, nil) {
			ready = false // without its setup a test says nothing
			break
		}
	}
	if ready {
	rows:
		for i, data := range rows {
			row := 0
			if data != nil {
				row = i + 1
			}
			for _, c := range phases[1] {
				if good := do(ctx, c, row, data); ctx.Err() != nil {
					break rows
				} else if !good && p.StopFail {
					stopped = true
					break rows
				}
			}
		}
	}
	interrupted := ctx.Err() != nil
	if len(phases[2]) > 0 {
		clean, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		for _, c := range phases[2] {
			do(clean, c, 0, nil)
		}
		cancel()
	}
	for i, t := range res.Targets {
		sum, n := 0.0, 0
		for _, s := range res.Steps {
			if c := s.Cells[i]; c.Status > 0 {
				sum, n = sum+c.TimeMs, n+1
			}
		}
		if n > 0 {
			t.AvgMs = float64(int(sum/float64(n)*10)) / 10
		}
	}
	switch {
	case interrupted:
		res.Status = "stopped"
	case res.Failed() > 0 || stopped || !ready:
		res.Status = "failed"
	default:
		res.Status = "passed"
	}
	res.DurationMs = time.Since(res.StartedAt).Milliseconds()
	return res
}

type runner struct {
	p      *Plan
	t      *Target
	scopes *engine.Scopes
	box    *engine.Sandbox
}

func (r *runner) send(ctx context.Context, req *model.Request, frozen *tmpl.Frozen, row int, data map[string]any, scopes *engine.Scopes, w *watch) *Cell {
	clear(scopes.Data)
	for k, v := range data {
		scopes.Data[k] = ojson.String(ojson.From(v))
	}
	sentAt := time.Now()
	var prepared *engine.Prepared
	o := engine.Options{Ctx: ctx, Collection: r.p.Collection, Scopes: scopes, CallbackBase: r.p.CallbackBase, Frozen: frozen, Iteration: max(row-1, 0),
		IterationCount: max(len(r.p.Rows), 1), Data: data, Tokens: r.p.Tokens, Sandbox: r.box, ScriptTimeout: r.p.ScriptTimeout, Send: engine.SendOpts{Origin: "send", MaxBody: 20 << 20}, KeepBody: true}
	o.OnPrepared = func(q *engine.Prepared, id string) {
		sentAt, prepared = time.Now(), q
		if w != nil && r.p.Delivery.Report && req.Callback.CorrelateBy != "response" && id != "" && q.Contains(id) {
			w.expect(id, sentAt)
		}
	}
	out := engine.Execute(r.t.apply(req, r.p.Collection), o)
	c := &Cell{Checks: out.Checks, Extracted: out.Extracted, Error: out.Err, sentAt: sentAt}
	if w != nil {
		if x := out.Response; r.p.Delivery.Report && req.Callback.CorrelateBy == "response" && x != nil && x.Err == "" && x.Status < 400 {
			if id := engine.CorrelationValue(req, x); id != "" {
				w.expect(id, sentAt)
			} else {
				c.Checks = append(c.Checks, engine.Check{Name: "Delivery report", Error: "the reply contains no message id to wait for"})
			}
		}
		defer func() {
			if c.Verdict != Skipped {
				r.p.follow(ctx, r.t, req, c, prepared, w)
			}
		}()
	}
	if q := out.Prepared; q != nil {
		c.Sent = &Sent{Method: q.Method, URL: q.URL, Headers: q.Headers}
		if len(q.Body) > 0 {
			if c.Sent.Body = clip(q.Body, 64<<10); !engine.IsText(q.Header("content-type"), q.Body) {
				c.Sent.Body = fmt.Sprintf("<%d bytes binary>", len(q.Body))
			}
		}
	}
	if out.Skipped {
		c.Verdict = Skipped
		return c
	}
	if x := out.Response; x != nil {
		c.TimeMs, c.Size, c.Status, c.StatusText, c.Headers = x.Timings.Total, x.BytesIn, x.Status, x.StatusText, x.Headers
		if x.Err != "" {
			c.Error, c.Status = x.Err, 0
		}
		c.ContentType, _ = x.Header("content-type")
		if engine.IsText(c.ContentType, x.Body) {
			c.Body, c.Cut = clip(x.Body, keepBody), len(x.Body) > keepBody
		} else if len(x.Body) <= keepBody {
			c.Body, c.Encoding = base64.StdEncoding.EncodeToString(x.Body), "base64"
		} else {
			c.Cut = true
		}
		c.reply = diff.Reply{Status: x.Status, ContentType: c.ContentType, Body: x.Body, TimeMs: x.Timings.Total}
		for _, h := range x.Headers {
			c.reply.Headers = append(c.reply.Headers, h)
		}
		if x.Err == "" && r.p.Contract != nil && out.Prepared != nil {
			c.Contract = r.p.Contract(req, out.Prepared, x)
		}
	}
	c.reply.Err = c.Error
	return c
}

func clip(b []byte, n int) string {
	if len(b) > n {
		return strings.ToValidUTF8(string(b[:n]), "")
	}
	return string(b)
}

func (p *Plan) step(ctx context.Context, c Case, rs []*runner, row int, data map[string]any) *Step {
	r := c.Request
	s := &Step{RequestID: r.ID, Name: r.Name, Folder: r.Folder, Method: r.Method, URL: r.URL, Phase: c.Phase, Row: row, Cells: make([]*Cell, len(rs))}
	if s.Phase == "" {
		s.Phase = "test"
	}
	// every target gets the same generated ids and random values, else the replies could not be compared
	frozen := tmpl.NewFrozen()
	comparing := s.Phase == "test" && (p.Golden != nil || p.Baseline >= 0 && len(rs) > 1)
	twice := comparing && p.Golden == nil && (p.Noise == "all" || p.Noise == "safe" && (r.Method == "GET" || r.Method == "HEAD"))
	var again *Cell
	var wg sync.WaitGroup
	for i, x := range rs {
		wg.Go(func() {
			if twice && i == p.Baseline {
				// the second call works on a copy, so that it cannot change variables for later requests
				cp := *x.scopes
				cp.Local, cp.Data, cp.Env, cp.Collection, cp.Globals = maps.Clone(cp.Local), map[string]string{}, maps.Clone(cp.Env), maps.Clone(cp.Collection), maps.Clone(cp.Globals)
				again = x.send(ctx, r, frozen, row, data, &cp, nil)
			}
			var w *watch
			if p.follows(s.Phase) {
				w = &watch{p: p, got: make(chan *Report, 1)}
			}
			s.Cells[i] = x.send(ctx, r, frozen, row, data, x.scopes, w)
		})
	}
	wg.Wait()
	rules := c.Rules
	if again != nil {
		if n := diff.Noise(again.reply, s.Cells[p.Baseline].reply, rules); len(n.Ignore)+len(n.TypeOnly) > 0 {
			s.Noise, rules = &n, rules.With(n)
		}
	}
	if comparing {
		s.Rules = &c.Rules
	}
	for i, cell := range s.Cells {
		if cell.Verdict == Skipped {
			continue
		}
		if comparing && p.Golden != nil {
			if want, has := p.Golden[GoldenKey(r.ID, row)]; has {
				cell.Diff = diff.Compare(want, cell.reply, rules)
			} else {
				cell.Checks = append(cell.Checks, engine.Check{Name: "Compared with a saved reply", Error: "no reply was saved for this request"})
			}
		} else if comparing && i != p.Baseline {
			if base := s.Cells[p.Baseline]; base.Verdict == Skipped {
				cell.Checks = append(cell.Checks, engine.Check{Name: "Compared with the baseline", Error: "the baseline skipped this request"})
			} else {
				cell.Diff = diff.Compare(base.reply, cell.reply, rules)
			}
		}
		if comparing && p.Golden == nil && i != p.Baseline && p.Delivery.Compare {
			cell.Delivery.compareWith(s.Cells[p.Baseline].Delivery)
		}
		cell.Verdict = verdict(r, cell)
	}
	return s
}

func verdict(r *model.Request, c *Cell) string {
	if c.Diff != nil && c.Diff.Count > 0 || len(c.Contract) > 0 || len(c.Delivery.texts()) > 0 {
		return Fail
	}
	expects := false // whether the request says itself which status is right
	for _, a := range r.Assertions {
		expects = expects || a.Type == "status" && (a.Enabled == nil || *a.Enabled)
	}
	for _, x := range c.Checks {
		if !x.Pass && !x.Skipped {
			return Fail
		}
		expects = expects || x.Source == "script"
	}
	switch {
	case c.Diff != nil: // the same as the expected reply, even if that is an error
		return Pass
	case c.Error != "", c.Status >= 400 && !expects:
		return Fail
	}
	return Pass
}

// Reply returns the full reply of a cell, for saving it as the expected one.
func (c *Cell) Reply() (diff.Reply, bool) {
	if c.Error != "" || c.Cut {
		return diff.Reply{}, false
	}
	body := []byte(c.Body)
	if c.Encoding == "base64" {
		var err error
		if body, err = base64.StdEncoding.DecodeString(c.Body); err != nil {
			return diff.Reply{}, false
		}
	}
	r := diff.Reply{Status: c.Status, ContentType: c.ContentType, Body: body, TimeMs: c.TimeMs}
	for _, h := range c.Headers {
		r.Headers = append(r.Headers, h)
	}
	return r, true
}
