package live

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/coder/websocket"

	"apistorm/internal/engine"
	"apistorm/internal/model"
)

const maxMessage = 32 << 20

type wsConn struct {
	s *Session
	c *websocket.Conn
}

// headerPairs lists reply headers in a stable order.
func headerPairs(h http.Header) [][2]string {
	out := [][2]string{}
	for k, vs := range h {
		for _, v := range vs {
			out = append(out, [2]string{k, v})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i][0] < out[j][0] || out[i][0] == out[j][0] && out[i][1] < out[j][1] })
	return out
}

func refused(status string, body io.Reader) error {
	msg := "The server answered HTTP " + status
	if b, _ := io.ReadAll(io.LimitReader(body, 1000)); len(strings.TrimSpace(string(b))) > 0 {
		msg += ": " + strings.ToValidUTF8(strings.TrimSpace(string(b)), "")
	}
	return model.Errf(502, "%s", msg)
}

// WebSocket connects and returns when the handshake is done. Cancelling ctx stops the attempt.
func (m *Manager) WebSocket(ctx context.Context, p *engine.Prepared, subprotocols []string, insecure bool, o Opening) (*Session, error) {
	s, err := m.create("ws", p.URL, o)
	if err != nil {
		return nil, err
	}
	head, host := http.Header{}, ""
	for _, h := range p.Headers {
		switch strings.ToLower(h[0]) {
		case "", "content-type", "content-length", "connection", "upgrade", "sec-websocket-key", "sec-websocket-version", "sec-websocket-extensions":
		case "host":
			host = h[1]
		case "sec-websocket-protocol": // the same as the setting
			subprotocols = append(subprotocols, strings.FieldsFunc(h[1], func(r rune) bool { return r == ',' || r == ' ' })...)
		case "user-agent":
			head.Set("User-Agent", h[1])
		default:
			head[h[0]] = append(head[h[0]], h[1])
		}
	}
	if head.Get("User-Agent") == "" {
		head.Set("User-Agent", "ApiStorm/"+engine.Version)
	}
	dial, cancel := context.WithTimeout(ctx, dialTime)
	defer cancel()
	stop := context.AfterFunc(s.ctx, cancel)
	defer stop()
	start := time.Now()
	c, res, err := websocket.Dial(dial, p.URL, &websocket.DialOptions{
		HTTPClient:   &http.Client{Transport: engine.Transport(insecure, true), CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		HTTPHeader:   head,
		Host:         host,
		Subprotocols: subprotocols,
		// offered like a browser does
		CompressionMode: websocket.CompressionContextTakeover,
		OnPingReceived:  func(context.Context, []byte) bool { s.push(Event{Type: "ping", Dir: "in"}); return true },
		OnPongReceived:  func(context.Context, []byte) { s.push(Event{Type: "pong", Dir: "in"}) },
	})
	if err != nil {
		s.drop()
		switch {
		case res != nil && res.StatusCode != http.StatusSwitchingProtocols && res.StatusCode != 0:
			return nil, refused(res.Status, res.Body)
		case errors.Is(dial.Err(), context.DeadlineExceeded):
			return nil, model.Errf(502, "No answer within %d seconds", int(dialTime.Seconds()))
		}
		return nil, model.Errf(502, "%s", engine.Explain(unwrapDial(err)))
	}
	c.SetReadLimit(maxMessage)
	s.opened(&wsConn{s, c}, &Info{Protocol: c.Subprotocol(), Status: res.StatusCode, Headers: headerPairs(res.Header), HandshakeMs: since(start)})
	go s.readWS(c)
	return s, nil
}

// unwrapDial removes the library's own words around the cause.
func unwrapDial(err error) error {
	for {
		next := errors.Unwrap(err)
		if next == nil || !strings.HasPrefix(err.Error(), "failed to ") {
			return err
		}
		err = next
	}
}

func (s *Session) readWS(c *websocket.Conn) {
	defer c.CloseNow()
	for {
		typ, b, err := c.Read(s.ctx)
		if err == nil {
			s.push(payload("in", b, typ == websocket.MessageBinary))
			continue
		}
		code, reason := 1006, ""
		var ce websocket.CloseError
		switch {
		case errors.As(err, &ce):
			code, reason = int(ce.Code), ce.Reason
		case s.ctx.Err() != nil:
			code, reason = 1001, "closed by ApiStorm"
			if cause := context.Cause(s.ctx); !errors.Is(cause, context.Canceled) {
				reason = cause.Error()
			}
		case errors.Is(err, websocket.ErrMessageTooBig):
			code, reason = 1009, fmt.Sprintf("a message was larger than %d MB", maxMessage>>20)
		default:
			reason = "the connection was lost: " + engine.Explain(unwrapDial(err))
		}
		s.finish("closed", Event{Code: &code, Reason: reason})
		return
	}
}

func (w *wsConn) send(ctx context.Context, m Message) (int, error) {
	typ, b := websocket.MessageText, []byte(m.Data)
	if m.Binary {
		var err error
		if b, err = base64.StdEncoding.DecodeString(strings.Join(strings.Fields(m.Data), "")); err != nil {
			return 0, model.Errf(400, "The message is not valid base64")
		}
		typ = websocket.MessageBinary
	}
	return w.s.sending(payload("out", b, m.Binary), func() error {
		if err := w.c.Write(ctx, typ, b); err != nil {
			return model.Errf(502, "Not sent: %s", engine.Explain(unwrapDial(err)))
		}
		return nil
	})
}

func (w *wsConn) ping(ctx context.Context) error {
	w.s.push(Event{Type: "ping", Dir: "out"})
	// a server that never answers must not cost the connection, so this waits without a time limit
	go func() { _ = w.c.Ping(ctx) }()
	return nil
}

func (*wsConn) end() error { return model.Errf(400, "Only gRPC streams can be ended") }

func (w *wsConn) close(code int, reason string) {
	if code == 0 {
		code = 1000
	}
	go func() { _ = w.c.Close(websocket.StatusCode(code), reason) }()
}
