package server

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/http"
	"time"

	"apistorm/internal/convert"
	"apistorm/internal/engine"
	"apistorm/internal/hooks"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/store"
	"apistorm/internal/tmpl"
)

// target is what a request is sent with.
type target struct {
	Request       *model.Request `json:"request"`
	EnvironmentID string         `json:"environmentId"`
	CollectionID  string         `json:"collectionId"`
	ClientID      string         `json:"clientId"`
	adhoc

	env  *model.Environment
	col  *model.Collection
	glob *model.Environment
	set  Settings
	tag  string // shown in the history
}

func (s *Server) resolve(t *target) error {
	if t.Request == nil {
		return model.Errf(400, "The request is missing")
	}
	return s.surroundings(t)
}

func (s *Server) surroundings(t *target) (err error) {
	if t.Request != nil {
		t.Request.Normalize()
	}
	if t.env, err = s.environment(t.EnvironmentID); err != nil {
		return err
	}
	if t.col, err = s.collection(t.CollectionID); err != nil {
		return err
	}
	if t.col == nil && t.Collection != nil {
		t.col = t.Collection.Normalize()
	}
	t.env = t.environment(t.env)
	if t.glob, err = s.globals(); err != nil {
		return err
	}
	t.set, err = s.settings()
	return err
}

func (s *Server) ctx(t *target) *tmpl.Ctx {
	sc := engine.NewScopes(t.env, t.col, t.glob.Variables)
	return &tmpl.Ctx{Layers: []map[string]string{sc.Env, sc.Collection, sc.Globals}, CallbackBase: s.callbackBase(t.set)}
}

func pairsJSON(h []engine.Header) []engine.Header {
	if h == nil {
		return []engine.Header{}
	}
	return h
}

func cut(b []byte, n int) string {
	if len(b) > n {
		return string(b[:n])
	}
	return string(b)
}

// describe turns a result into what the page shows.
func describe(r *engine.Result) ok {
	out := ok{"requestId": nil, "waitingForCallback": false, "skipped": r.Skipped, "scripts": r.Scripts, "assertions": r.Checks, "extracted": r.Extracted, "updated": nil}
	if p := r.Prepared; p != nil {
		var b any
		if len(p.Body) > 0 {
			if b = cut(p.Body, 200_000); !engine.IsText(p.Header("content-type"), p.Body) {
				b = fmt.Sprintf("<%d bytes binary>", len(p.Body))
			}
		}
		out["prepared"] = ok{"method": p.Method, "url": p.URL, "headers": pairsJSON(p.Headers), "body": b, "signing": p.Signing}
	} else {
		out["prepared"] = nil
	}
	res := r.Response
	switch {
	case r.Skipped:
		out["response"] = ok{"error": "Request skipped by pm.execution.skipRequest()", "skipped": true, "timings": ok{}}
	case res == nil:
		msg := r.Err
		if msg == "" {
			msg = "Request was not sent"
		}
		out["response"] = ok{"error": msg, "timings": ok{}}
	case res.Err != "":
		out["response"] = ok{"error": res.Err, "errorCode": res.ErrCode, "timings": res.Timings}
	default:
		ct, _ := res.Header("content-type")
		text, enc := string(res.Body), "text"
		if !engine.IsText(ct, res.Body) {
			text, enc = base64.StdEncoding.EncodeToString(res.Body), "base64"
		}
		reds := res.Redirects
		if reds == nil {
			reds = []engine.Redirect{}
		}
		out["response"] = ok{"status": res.Status, "statusText": res.StatusText, "httpVersion": res.HTTPVersion, "headers": pairsJSON(res.Headers), "timings": res.Timings, "size": res.BytesIn,
			"bodySize": len(res.Body), "contentType": ct, "truncated": res.Truncated, "redirects": reds, "finalUrl": res.FinalURL, "reused": res.Reused, "body": text, "bodyEncoding": enc}
	}
	return out
}

type cancelKey struct{ user, client string }

func (s *Server) send(c *call) (any, error) {
	t := &target{}
	if err := c.read(t); err != nil {
		return nil, err
	}
	if err := s.resolve(t); err != nil {
		return nil, err
	}
	if !t.Request.IsHTTP() {
		return nil, model.Errf(400, "This request is not an HTTP request")
	}
	ctx, cancel := context.WithCancel(c.r.Context())
	defer cancel()
	if t.ClientID != "" {
		k := cancelKey{c.user.ID, t.ClientID}
		s.sends.Store(k, cancel)
		defer s.sends.Delete(k)
	}
	return s.sendOnce(ctx, c.user, t)
}

func (s *Server) sendOnce(ctx context.Context, u *store.User, t *target) (ok, error) {
	_, out, err := s.sendResult(ctx, u, t)
	return out, err
}

// expect waits for the callback that belongs to a request and tells the page of the user about it.
func (s *Server) expect(u *store.User, t *target, id string, sentAt time.Time) {
	s.rcv.hub.Wait(id, "", sentAt, time.Duration(t.set.CallbackWaitMs)*time.Millisecond, func(c *hooks.Capture, d time.Duration) {
		s.hub.emit(u.ID, "callback-matched", ok{"requestId": id, "clientId": t.ClientID, "capture": c, "latencyMs": c.LatencyMs})
	}, func() {
		s.hub.emit(u.ID, "callback-timeout", ok{"requestId": id, "clientId": t.ClientID})
	})
}

func (s *Server) sendResult(ctx context.Context, u *store.User, t *target) (*engine.Result, ok, error) {
	waiting, sentAt := "", time.Now()
	scopes, changes := engine.NewScopes(t.env, t.col, t.glob.Variables), engine.NewChanges()
	r := engine.Execute(t.Request, engine.Options{Ctx: ctx, Collection: t.col, Scopes: scopes, Changes: changes, CallbackBase: s.callbackBase(t.set), Tokens: s.tokens, IterationCount: 1,
		ScriptTimeout: time.Duration(t.set.ScriptTimeoutMs) * time.Millisecond, Send: engine.SendOpts{Origin: "send", MaxBody: 50 << 20}, KeepBody: true,
		OnPrepared: func(p *engine.Prepared, id string) {
			sentAt = time.Now()
			if t.Request.Callback.CorrelateBy != "response" && id != "" && p.Contains(id) {
				waiting = id
				s.expect(u, t, id, sentAt)
			}
		}})
	good := r.Response != nil && r.Response.Err == ""
	if good && t.Request.Callback.CorrelateBy == "response" {
		if waiting = engine.CorrelationValue(t.Request, r.Response); waiting != "" {
			s.expect(u, t, waiting, sentAt)
		}
	} else if waiting != "" && !good {
		s.rcv.hub.Cancel(waiting)
	}
	if t.env == nil && len(changes.Env) > 0 {
		for _, l := range [][]engine.ScriptResult{r.Scripts.Pre, r.Scripts.Post} {
			if len(l) > 0 {
				l[0].Logs = append(l[0].Logs, engine.Log{Level: "warn", Text: "pm.environment.set had no effect: no environment is selected", At: time.Now().UnixMilli()})
				break
			}
		}
	}
	updated, err := s.keepVariables(u, t, r, scopes, changes)
	if err != nil {
		return nil, nil, err
	}
	out := describe(r)
	if good && waiting != "" {
		out["waitingForCallback"], out["requestId"] = true, waiting
	}
	if updated != nil {
		out["updated"] = updated
	}
	id, err := s.remember(u, t, r, out)
	out["historyId"] = id
	return r, out, err
}

// keepVariables stores what extraction rules and scripts changed. Only the changed variables are
// written to the latest version, so that parallel sends and edits do not overwrite each other.
func (s *Server) keepVariables(u *store.User, t *target, r *engine.Result, sc *engine.Scopes, ch *engine.Changes) (ok, error) {
	if len(r.Extracted)+len(ch.Env)+len(ch.Globals)+len(ch.Collection) == 0 {
		return nil, nil
	}
	s.varsMu.Lock()
	defer s.varsMu.Unlock()
	extracted := map[string]bool{}
	for k := range r.Extracted {
		extracted[k] = true
	}
	updated := ok{}
	// update loads the latest version, applies fn and tries again when somebody saved in between
	update := func(load func() (vars *[]model.KV, put func() store.Put, err error), apply func([]model.KV) ([]model.KV, bool)) (int64, error) {
		for try := 0; ; try++ {
			vars, put, err := load()
			if err != nil || vars == nil {
				return 0, err
			}
			next, changed := apply(*vars)
			if !changed {
				return 0, nil
			}
			*vars = next
			p := put()
			p.Quiet = true
			d, err := s.st.Put(p)
			var conflict *store.ErrConflict
			if errors.As(err, &conflict) && try < 5 {
				continue
			}
			if err != nil {
				return 0, err
			}
			return d.Rev, nil
		}
	}
	both := func(own map[string]string, change map[string]bool, withExtracted bool) func([]model.KV) ([]model.KV, bool) {
		return func(l []model.KV) ([]model.KV, bool) {
			a, b := false, false
			if withExtracted {
				l, a = engine.ApplyChanges(l, r.Extracted, extracted)
			}
			l, b = engine.ApplyChanges(l, own, change)
			return l, a || b
		}
	}
	if t.env != nil {
		var e *model.Environment
		rev, err := update(func() (*[]model.KV, func() store.Put, error) {
			var err error
			if e, err = s.environment(t.env.ID); err != nil || e == nil {
				return nil, nil, err
			}
			return &e.Variables, func() store.Put { return environmentPut(e, u.Name, e.Rev) }, nil
		}, both(sc.Env, ch.Env, true))
		if err != nil {
			return nil, err
		}
		if rev > 0 {
			e.Rev = rev
			updated["environment"] = e
		}
	}
	var g *model.Environment
	rev, err := update(func() (*[]model.KV, func() store.Put, error) {
		var err error
		if g, err = s.globals(); err != nil {
			return nil, nil, err
		}
		return &g.Variables, func() store.Put { return globalsPut(g.Variables, u.Name, g.Rev) }, nil
	}, both(sc.Globals, ch.Globals, t.env == nil))
	if err != nil {
		return nil, err
	}
	if rev > 0 {
		updated["globals"], updated["globalsRev"] = g.Variables, rev
	}
	if t.col != nil && len(ch.Collection) > 0 {
		rev, err := update(func() (*[]model.KV, func() store.Put, error) {
			col, err := s.collection(t.col.ID)
			if err != nil || col == nil {
				return nil, nil, err
			}
			return &col.Variables, func() store.Put { return collectionPut(col, u.Name, col.Rev) }, nil
		}, both(sc.Collection, ch.Collection, false))
		if err != nil {
			return nil, err
		}
		if rev > 0 {
			s.hub.emit("", "workspace-changed", ok{"what": "all"})
		}
	}
	if len(updated) == 0 {
		return nil, nil
	}
	s.hub.emit("", "workspace-changed", ok{"what": "environments"})
	return updated, nil
}

/* ---------------------------------------------------------------- history */

const maxKept = 1 << 20 // larger responses are not kept in the history

func (s *Server) remember(u *store.User, t *target, r *engine.Result, out ok) (string, error) {
	req := t.Request.Clone()
	req.ID, req.Rev = model.UUID(), 0
	for i := range req.Body.Form { // uploaded files would fill the history
		if len(req.Body.Form[i].Data) > 64<<10 {
			req.Body.Form[i].Data = ""
		}
	}
	item := ok{"id": model.UUID(), "at": time.Now().UTC().Format(time.RFC3339Nano), "environmentId": t.EnvironmentID, "collectionId": t.CollectionID, "request": req, "status": 0, "error": nil, "timeMs": nil, "size": 0}
	if r.Err != "" {
		item["error"] = r.Err
	}
	if t.tag != "" {
		item["tag"] = t.tag
	}
	if res := r.Response; res != nil {
		item["timeMs"], item["size"] = res.Timings.Total, res.BytesIn
		if res.Err != "" {
			item["error"] = res.Err
		} else {
			item["status"] = res.Status
		}
	}
	e := store.Entry{Kind: "history", ID: item["id"].(string), Owner: u.ID, Body: body(item)}
	if d := body(out); len(d) <= maxKept {
		e.Detail = d
	}
	if err := s.st.AddEntry(e); err != nil {
		return "", err
	}
	if _, err := s.st.DeleteEntries(store.Prune{Kind: "history", Owner: u.ID, KeepNewest: t.set.HistoryLimit}); err != nil {
		return "", err
	}
	s.hub.emit(u.ID, "history-changed", ok{})
	return e.ID, nil
}

func (s *Server) history(c *call) (any, error) {
	list, err := s.st.Entries("history", c.user.ID, 10000)
	out := []json.RawMessage{}
	for _, e := range list {
		out = append(out, e.Body)
	}
	return out, err
}

// historyItem returns the response that was received at the time.
func (s *Server) historyItem(c *call) (any, error) {
	e, err := s.st.Entry("history", c.id())
	if err != nil {
		return nil, err
	}
	if e.Owner != c.user.ID {
		return nil, store.ErrNotFound
	}
	var result any
	if e.Detail != nil {
		result = json.RawMessage(e.Detail)
	}
	return ok{"item": json.RawMessage(e.Body), "result": result}, nil
}

func (s *Server) clearHistory(c *call) (any, error) {
	p := store.Prune{Kind: "history", Owner: c.user.ID, ID: c.id(), All: c.id() == ""}
	n, err := s.st.DeleteEntries(p)
	return ok{"ok": true, "deleted": n}, err
}

func (s *Server) cancelSend(c *call) (any, error) {
	var b struct{ ClientID string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if f, found := s.sends.Load(cancelKey{c.user.ID, b.ClientID}); found {
		f.(context.CancelFunc)()
	}
	return nil, nil
}

/* ------------------------------------------------------- preview and code */

func (s *Server) preview(c *call) (any, error) {
	t := &target{}
	if err := c.read(t); err != nil {
		return nil, err
	}
	if err := s.resolve(t); err != nil {
		return nil, err
	}
	p, err := engine.Prepare(t.Request, s.ctx(t), t.col, nil)
	if err != nil {
		return nil, err
	}
	var b any
	if len(p.Body) > 0 {
		b = cut(p.Body, 100_000)
	}
	return ok{"method": p.Method, "url": p.URL, "headers": pairsJSON(p.Headers), "body": b}, nil
}

var languages = convert.Languages

func (s *Server) codegen(c *call) (any, error) {
	var b struct {
		target
		Lang    string `json:"lang"`
		Resolve bool   `json:"resolve"`
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if err := s.resolve(&b.target); err != nil {
		return nil, err
	}
	if b.Lang == "k6" {
		return ok{"code": convert.ToK6(s.k6(&b.target, b.Request.Name, []*model.Request{b.Request}))}, nil
	}
	ctx := &tmpl.Ctx{Raw: true}
	if b.Resolve {
		ctx = s.ctx(&b.target)
	}
	p, err := engine.Prepare(b.Request, ctx, b.col, nil)
	if err != nil {
		return nil, err
	}
	code, err := convert.Code(b.Lang, p, b.Request.Settings.Insecure)
	return ok{"code": code}, err
}

func (s *Server) k6(t *target, name string, reqs []*model.Request) convert.K6 {
	cfg := model.DefaultRun()
	cfg.Mode, cfg.VUs, cfg.Iterations = "vus", 1, 1
	return convert.K6{Name: name, Requests: reqs, Collection: t.col, Environment: t.env, Globals: t.glob.Variables, Config: cfg, CallbackBase: s.callbackBase(t.set)("")}
}

func (s *Server) parseCurl(c *call) (any, error) {
	var b struct{ Text string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	return convert.ParseCurl(b.Text)
}

/* ------------------------------------------------------------------ OAuth */

func (s *Server) loadTokens() error {
	m := map[string]*engine.Token{}
	if d, err := s.st.Get("oauth", "tokens"); err == nil {
		_ = json.Unmarshal(d.Body, &m)
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	s.tokens = engine.NewTokens(m)
	s.tokens.Save = func(m map[string]*engine.Token) {
		if _, err := s.st.Put(store.Put{Kind: "oauth", ID: "tokens", Body: body(m), Quiet: true}); err != nil {
			s.cfg.Log("cannot store OAuth tokens: " + err.Error())
		}
	}
	return nil
}

type oauthRequest struct {
	target
	Auth  model.Auth `json:"auth"`
	Peek  bool       `json:"peek"`
	Force bool       `json:"force"`
}

func (s *Server) oauth(c *call) (*oauthRequest, *tmpl.Ctx, error) {
	b := &oauthRequest{}
	if err := c.read(b); err != nil {
		return nil, nil, err
	}
	if err := s.surroundings(&b.target); err != nil {
		return nil, nil, err
	}
	if b.Auth.Type() == "inherit" && b.col != nil {
		b.Auth = b.col.Auth
	}
	if b.Auth.Type() != "oauth2" {
		return nil, nil, model.Errf(400, "This request does not use OAuth 2.0")
	}
	return b, s.ctx(&b.target), nil
}

func (s *Server) oauthToken(c *call) (any, error) {
	b, ctx, err := s.oauth(c)
	if err != nil {
		return nil, err
	}
	if b.Peek {
		return ok{"token": s.tokens.Peek(b.Auth, ctx.Expand).Info()}, nil
	}
	t, err := s.tokens.Get(b.Auth, ctx.Expand, b.Force, b.Request != nil && b.Request.Settings.Insecure)
	if err != nil {
		return nil, err
	}
	return ok{"token": t.Info()}, nil
}

func (s *Server) oauthAuthorize(c *call) (any, error) {
	b, ctx, err := s.oauth(c)
	if err != nil {
		return nil, err
	}
	redirect := ctx.Expand(b.Auth.S("redirectUri"))
	if redirect == "" {
		if redirect = s.cfg.PublicURL; redirect == "" {
			redirect = "http://" + c.r.Host
		}
		redirect += "/oauth2/callback"
	}
	u, err := s.tokens.StartAuthorization(b.Auth, ctx.Expand, redirect)
	return ok{"url": u, "redirectUri": redirect}, err
}

func (s *Server) oauthCallback(w http.ResponseWriter, r *http.Request) {
	title, msg, good := "Signed in", "ApiStorm received the access token. You can close this window.", true
	q := r.URL.Query()
	if e := q.Get("error"); e != "" {
		if d := q.Get("error_description"); d != "" {
			e = d
		}
		title, msg, good = "Sign-in failed", e, false
	} else if t, err := s.tokens.FinishAuthorization(q.Get("state"), q.Get("code")); err != nil {
		title, msg, good = "Sign-in failed", err.Error(), false
	} else {
		s.hub.emit("", "oauth2-token", ojson.Of("key", t.Key))
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; style-src 'unsafe-inline'")
	if !good {
		w.WriteHeader(400)
	}
	fmt.Fprintf(w, `<!doctype html><meta charset="utf-8"><title>%s</title><body style="font:15px system-ui;padding:40px"><h2>%s</h2><p>%s</p>`, title, title, html.EscapeString(msg))
}
