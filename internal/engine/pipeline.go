package engine

import (
	"context"
	"maps"
	"strings"
	"time"

	"apistorm/internal/model"
	"apistorm/internal/tmpl"
)

// Options describe how to run one request. Single sends, comparisons, load tests and schedules
// all go through Execute, so they behave the same.
type Options struct {
	Ctx            context.Context
	Collection     *model.Collection
	Scopes         *Scopes
	Changes        *Changes // nil when script changes are not stored
	CallbackBase   func(string) string
	Frozen         *tmpl.Frozen
	Iteration      int
	IterationCount int
	VU             int
	Data           map[string]any
	Tokens         *Tokens
	Sandbox        *Sandbox // created when needed
	ScriptTimeout  time.Duration
	Send           SendOpts // Timeout 0 uses the request's own setting
	KeepBody       bool
	NoRedirects    bool // even when the request would follow them
	OnPrepared     func(p *Prepared, requestID string)
}

type ScriptResults struct {
	Pre  []ScriptResult `json:"pre"`
	Post []ScriptResult `json:"post"`
}

type Result struct {
	Skipped     bool
	Request     *model.Request // as changed by scripts
	Prepared    *Prepared
	Response    *Response
	Checks      []Check
	Extracted   map[string]string
	Scripts     ScriptResults
	NextRequest *string
	Err         string // the request was not sent
	RequestID   string
}

func HasScripts(r *model.Request, c *model.Collection) bool {
	return r.Scripts.Any() || c != nil && c.Scripts.Any()
}

func needsBody(r *model.Request, c *model.Collection) bool {
	return NeedsBody(r) || strings.TrimSpace(r.Scripts.Post) != "" || c != nil && strings.TrimSpace(c.Scripts.Post) != "" || r.Callback.CorrelateBy == "response"
}

type step struct{ source, code string }

func steps(c *model.Collection, own string, pick func(model.Scripts) string) []step {
	var out []step
	if c != nil && strings.TrimSpace(pick(c.Scripts)) != "" {
		out = append(out, step{"collection", pick(c.Scripts)})
	}
	if strings.TrimSpace(own) != "" {
		out = append(out, step{"request", own})
	}
	return out
}

// Execute runs one request end to end: pre-request scripts, token, sending, checks, extraction, post-response scripts.
func Execute(stored *model.Request, o Options) *Result {
	if o.Ctx == nil {
		o.Ctx = context.Background()
	}
	out := &Result{Checks: []Check{}, Extracted: map[string]string{}, Scripts: ScriptResults{Pre: []ScriptResult{}, Post: []ScriptResult{}}}
	prep, c, done := prepare(stored, &o, out)
	if !done {
		return out
	}
	req := out.Request
	out.Prepared = prep
	if o.OnPrepared != nil {
		o.OnPrepared(prep, c.RequestID)
	}
	s := o.Send
	s.Ctx = o.Ctx
	if s.Timeout <= 0 {
		s.Timeout = time.Duration(req.Settings.TimeoutMs) * time.Millisecond
	}
	s.Follow = !o.NoRedirects && *req.Settings.FollowRedirects
	s.Insecure = s.Insecure || req.Settings.Insecure
	s.HTTP1 = s.HTTP1 || req.Settings.HTTPVersion == "1.1"
	s.Discard = !o.KeepBody && !needsBody(req, o.Collection)
	res := Send(prep, s)
	out.Response = res
	out.RequestID = c.RequestID
	if res.Err != "" {
		return out
	}
	body := &lazyJSON{body: res.Body}
	checks := runAssertions(req.Assertions, res, body, c.Expand)
	out.Extracted = runExtract(req.Extract, res, body)
	maps.Copy(o.Scopes.Local, out.Extracted)
	out.Checks = append(checks, out.Checks...)
	if out.Checks == nil {
		out.Checks = []Check{}
	}
	for _, st := range steps(o.Collection, req.Scripts.Post, func(s model.Scripts) string { return s.Post }) {
		r := o.script(st, "post", req, res, c)
		out.Scripts.Post = append(out.Scripts.Post, r)
		out.Checks = append(out.Checks, r.Tests...)
		if r.HasNext {
			out.NextRequest = &r.NextRequest
		}
		if r.Error != "" {
			out.Checks = append(out.Checks, Check{Name: "Post-response script (" + st.source + ") failed", Error: r.Error, Source: "script"})
		}
	}
	return out
}

func (o *Options) script(st step, phase string, req *model.Request, res *Response, c *tmpl.Ctx) ScriptResult {
	if o.Sandbox == nil {
		o.Sandbox = NewSandbox()
	}
	r := o.Sandbox.run(st.code, &scriptRun{
		ctx: o.Ctx, phase: phase, request: req, response: res, scopes: o.Scopes, changes: o.Changes, iteration: o.Iteration, iterationCount: o.IterationCount,
		data: o.Data, expand: c.Expand, timeout: o.ScriptTimeout,
		send: func(x *model.Request) *Response {
			p, err := Prepare(x, c, nil, nil)
			if err != nil {
				return &Response{Err: err.Error()}
			}
			s := o.Send
			s.Ctx, s.Timeout, s.Follow, s.Discard = o.Ctx, 30*time.Second, true, false
			s.Insecure = s.Insecure || req.Settings.Insecure
			return Send(p, s)
		},
	})
	r.Source = st.source
	return r
}

// prepare runs the pre-request scripts and builds the request. ok is false when nothing should be sent.
func prepare(stored *model.Request, o *Options, out *Result) (p *Prepared, c *tmpl.Ctx, ok bool) {
	req := stored
	pre := steps(o.Collection, stored.Scripts.Pre, func(s model.Scripts) string { return s.Pre })
	if len(pre) > 0 {
		req = stored.Clone().Normalize() // scripts may change it
	}
	out.Request = req
	c = &tmpl.Ctx{Layers: o.Scopes.layers(), CallbackBase: o.CallbackBase, Iteration: o.Iteration, VU: o.VU, Frozen: o.Frozen}
	for _, st := range pre {
		r := o.script(st, "pre", req, nil, c)
		out.Scripts.Pre = append(out.Scripts.Pre, r)
		out.Checks = append(out.Checks, r.Tests...)
		if r.HasNext {
			out.NextRequest = &r.NextRequest
		}
		if r.Error != "" {
			out.Err = "Pre-request script (" + st.source + "): " + r.Error
			return nil, c, false
		}
		if r.SkipRequest {
			out.Skipped = true
			return nil, c, false
		}
	}
	var tok *Token
	var err error
	if auth := EffectiveAuth(req, o.Collection); auth.Type() == "oauth2" && o.Tokens != nil {
		if tok, err = o.Tokens.Get(auth, c.Expand, false, req.Settings.Insecure); err != nil {
			out.Err = err.Error()
			return nil, c, false
		}
	}
	if p, err = Prepare(req, c, o.Collection, tok); err != nil {
		out.Err = err.Error()
		return nil, c, false
	}
	return p, c, true
}

// PrepareOnly builds a request without sending it, for WebSocket, SSE and gRPC.
func PrepareOnly(stored *model.Request, o Options) (*Prepared, *tmpl.Ctx, error) {
	if o.Ctx == nil {
		o.Ctx = context.Background()
	}
	out := &Result{}
	p, c, ok := prepare(stored, &o, out)
	if !ok {
		if out.Skipped {
			out.Err = "Request skipped by pm.execution.skipRequest()"
		}
		return nil, c, model.Errf(400, "%s", out.Err)
	}
	return p, c, nil
}
