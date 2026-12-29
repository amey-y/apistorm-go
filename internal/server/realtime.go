package server

import (
	"encoding/json"
	"strings"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/live"
	"apistorm/internal/model"
	"apistorm/internal/store"
	"apistorm/internal/tmpl"
)

// liveRoutes are WebSocket, server-sent events and gRPC.
func (s *Server) liveRoutes() {
	s.route("GET /api/sessions", store.Viewer, func(c *call) (any, error) { return s.live.List(c.user.ID), nil })
	s.route("GET /api/sessions/{id}", store.Viewer, func(c *call) (any, error) { return s.live.Get(c.user.ID, c.id()) })
	s.route("POST /api/sessions/{id}/send", store.Editor, s.sessionSend)
	s.route("POST /api/sessions/{id}/ping", store.Editor, func(c *call) (any, error) { return nil, s.live.Ping(c.user.ID, c.id()) })
	s.route("POST /api/sessions/{id}/end", store.Editor, func(c *call) (any, error) { return nil, s.live.End(c.user.ID, c.id()) })
	s.route("POST /api/sessions/{id}/close", store.Editor, func(c *call) (any, error) {
		var b struct {
			Code   int    `json:"code"`
			Reason string `json:"reason"`
		}
		if err := c.read(&b); err != nil {
			return nil, err
		}
		if b.Code != 0 && b.Code != 1000 && (b.Code < 3000 || b.Code > 4999) {
			return nil, model.Errf(400, "A client may close with code 1000 or 3000 to 4999")
		}
		if len(b.Reason) > 123 {
			return nil, model.Errf(400, "The reason may have at most 123 bytes")
		}
		return nil, s.live.Close(c.user.ID, c.id(), b.Code, b.Reason)
	})
	s.route("POST /api/realtime/connect", store.Editor, s.realtimeConnect)
	s.route("POST /api/grpc/describe", store.Editor, s.grpcDescribe)
	s.route("POST /api/grpc/invoke", store.Editor, s.grpcInvoke)
}

func (s *Server) sessionSend(c *call) (any, error) {
	var b struct {
		target
		live.Message
		Interpolate bool `json:"interpolate"`
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if b.Interpolate {
		if err := s.surroundings(&b.target); err != nil {
			return nil, err
		}
		x := s.ctx(&b.target)
		b.Data = x.Expand(b.Data)
		var text string
		if json.Unmarshal(b.JSON, &text) == nil {
			b.JSON, _ = json.Marshal(x.Expand(text))
		}
	}
	n, err := s.live.Send(c.user.ID, c.id(), b.Message)
	if err != nil {
		return nil, err
	}
	return ok{"ok": true, "size": n}, nil
}

// prepareLive runs the pre-request scripts and resolves variables and auth. Nothing is sent, except for an OAuth token.
func (s *Server) prepareLive(c *call, t *target, r *model.Request) (*engine.Prepared, *tmpl.Ctx, error) {
	sc := engine.NewScopes(t.env, t.col, t.glob.Variables)
	return engine.PrepareOnly(r, engine.Options{Ctx: c.r.Context(), Collection: t.col, Scopes: sc, Changes: engine.NewChanges(), CallbackBase: s.callbackBase(t.set), Tokens: s.tokens,
		IterationCount: 1, ScriptTimeout: time.Duration(t.set.ScriptTimeoutMs) * time.Millisecond, Send: engine.SendOpts{Origin: "send"}})
}

func (s *Server) realtimeConnect(c *call) (any, error) {
	t := &target{}
	if err := c.read(t); err != nil {
		return nil, err
	}
	if err := s.resolve(t); err != nil {
		return nil, err
	}
	r := t.Request
	if r.Protocol != "ws" && r.Protocol != "sse" {
		return nil, model.Errf(400, "This request is not a WebSocket or event stream request")
	}
	p, x, err := s.prepareLive(c, t, r)
	if err != nil {
		return nil, err
	}
	o := live.Opening{User: c.user.ID, ClientID: t.ClientID, Name: r.Name}
	var ses *live.Session
	if r.Protocol == "ws" {
		var ws struct {
			Subprotocols string `json:"subprotocols"`
		}
		if len(r.WS) > 0 {
			if err := json.Unmarshal(r.WS, &ws); err != nil {
				return nil, model.Errf(400, "The WebSocket settings are not valid: %v", err)
			}
		}
		subs := strings.FieldsFunc(x.Expand(ws.Subprotocols), func(r rune) bool { return r == ',' || r == ' ' })
		ses, err = s.live.WebSocket(c.r.Context(), p, subs, r.Settings.Insecure, o)
	} else {
		ses, err = s.live.EventStream(c.r.Context(), p, r.Settings.Insecure, r.Settings.HTTPVersion == "1.1", o)
	}
	if err != nil {
		return nil, err
	}
	return ok{"id": ses.ID}, nil
}

type grpcSettings struct {
	Target      string       `json:"target"`
	TLS         *bool        `json:"tls"`
	ProtoSource string       `json:"protoSource"`
	Protos      []live.Proto `json:"protos"`
	Service     string       `json:"service"`
	Method      string       `json:"method"`
	Message     model.Text   `json:"message"`
}

// grpcCall fills in a call. Headers and auth of the request go out as metadata.
func (s *Server) grpcCall(c *call) (*live.Call, *target, error) {
	var b struct {
		target
		Refresh   bool  `json:"refresh"`
		Live      bool  `json:"live"`
		SendFirst *bool `json:"sendFirst"`
	}
	if err := c.read(&b); err != nil {
		return nil, nil, err
	}
	t := &b.target
	if err := s.resolve(t); err != nil {
		return nil, nil, err
	}
	var g grpcSettings
	if len(t.Request.GRPC) > 0 {
		if err := json.Unmarshal(t.Request.GRPC, &g); err != nil {
			return nil, nil, model.Errf(400, "The gRPC settings are not valid: %v", err)
		}
	}
	r := t.Request.Clone()
	r.Protocol, r.URL, r.Method, r.Params, r.Body = "http", "http://grpc.invalid/", "POST", nil, model.Body{Mode: "none"}
	p, x, err := s.prepareLive(c, t, r)
	if err != nil {
		return nil, nil, err
	}
	return &live.Call{Target: x.Expand(g.Target), TLS: g.TLS == nil || *g.TLS, Insecure: r.Settings.Insecure, Metadata: p.Headers, ProtoSource: g.ProtoSource, Protos: g.Protos, Refresh: b.Refresh,
		Service: g.Service, Method: g.Method, Message: x.Expand(string(g.Message)), NoFirst: b.SendFirst != nil && !*b.SendFirst, Live: b.Live, Timeout: time.Duration(r.Settings.TimeoutMs) * time.Millisecond}, t, nil
}

func (s *Server) grpcDescribe(c *call) (any, error) {
	call, _, err := s.grpcCall(c)
	if err != nil {
		return nil, err
	}
	l, err := s.live.Describe(c.r.Context(), call)
	return ok{"services": l}, err
}

func (s *Server) grpcInvoke(c *call) (any, error) {
	call, t, err := s.grpcCall(c)
	if err != nil {
		return nil, err
	}
	reply, ses, err := s.live.Invoke(c.r.Context(), call, live.Opening{User: c.user.ID, ClientID: t.ClientID, Name: t.Request.Name})
	switch {
	case err != nil:
		return nil, err
	case ses != nil:
		return ok{"streaming": true, "id": ses.ID}, nil
	}
	return reply, nil
}
