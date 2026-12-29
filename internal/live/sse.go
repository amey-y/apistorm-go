package live

import (
	"bufio"
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/model"
)

// EventStream connects to a server-sent events address.
func (m *Manager) EventStream(ctx context.Context, p *engine.Prepared, insecure, http1 bool, o Opening) (*Session, error) {
	s, err := m.create("sse", p.URL, o)
	if err != nil {
		return nil, err
	}
	q := *p
	for _, d := range [][2]string{{"Accept", "text/event-stream"}, {"Cache-Control", "no-cache"}, {"Accept-Encoding", "identity"}} {
		if q.Header(d[0]) == "" {
			q.Headers = append(q.Headers[:len(q.Headers):len(q.Headers)], engine.Header(d))
		}
	}
	errTime := model.Errf(502, "No answer within %d seconds", int(dialTime.Seconds()))
	timer := time.AfterFunc(dialTime, func() { s.cancel(errTime) })
	stop := context.AfterFunc(ctx, func() { s.cancel(nil) }) // the user gave up while connecting
	start := time.Now()
	res, err := engine.Open(s.ctx, &q, engine.SendOpts{Insecure: insecure, HTTP1: http1})
	inTime, wanted := timer.Stop(), stop()
	if err == nil && res.StatusCode >= 300 {
		err = refused(res.Status, res.Body)
		if l := res.Header.Get("Location"); l != "" && res.StatusCode < 400 {
			err = model.Errf(502, "The server redirects to %s. Use that address", l)
		}
		res.Body.Close()
	} else if err == nil && (!inTime || !wanted) {
		res.Body.Close()
		err = context.Canceled
	}
	if err != nil {
		cause := context.Cause(s.ctx)
		s.drop()
		var me *model.Error
		switch {
		case errors.Is(cause, errTime):
			return nil, errTime
		case errors.As(err, &me):
			return nil, err
		}
		return nil, model.Errf(502, "%s", engine.Explain(err))
	}
	s.opened(sseConn{s}, &Info{Status: res.StatusCode, Headers: headerPairs(res.Header), ConnectMs: since(start), ContentType: res.Header.Get("Content-Type")})
	if ct := strings.ToLower(res.Header.Get("Content-Type")); !strings.HasPrefix(ct, "text/event-stream") {
		s.push(Event{Type: "error", Message: "The reply is not an event stream (content type " + or(ct, "missing") + "). It is read as one anyway."})
	}
	go func() {
		defer res.Body.Close()
		err := readEvents(res.Body, s.push)
		reason := "the server ended the stream"
		if s.ctx.Err() != nil {
			reason = "closed by you"
			if cause := context.Cause(s.ctx); !errors.Is(cause, context.Canceled) {
				reason = cause.Error()
			} else if s.m.ctx.Err() != nil {
				reason = "closed by ApiStorm"
			}
		} else if err != nil {
			reason = "the connection was lost: " + engine.Explain(err)
		}
		s.finish("closed", Event{Reason: reason})
	}()
	return s, nil
}

func or(s, def string) string {
	if s == "" {
		return def
	}
	return s
}

var errLong = errors.New("an event was larger than 32 MB")

// lines splits at \n, \r\n and \r without waiting for the byte after a \r.
type lines struct {
	r  *bufio.Reader
	cr bool
}

func (l *lines) next(limit int) (string, error) {
	var b []byte
	for {
		c, err := l.r.ReadByte()
		if err != nil {
			return "", err // an unfinished line does not count
		}
		wasCR := l.cr
		l.cr = false
		switch {
		case c == '\n' && wasCR:
			continue
		case c == '\r':
			l.cr = true
			return string(b), nil
		case c == '\n':
			return string(b), nil
		}
		if b = append(b, c); len(b) > limit {
			return "", errLong
		}
	}
}

// readEvents follows the event stream format of the HTML standard.
func readEvents(r io.Reader, push func(Event)) error {
	l := &lines{r: bufio.NewReader(r)}
	var name, last string
	var data strings.Builder
	has, first := false, true
	for {
		line, err := l.next(maxMessage)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if first {
			line, first = strings.TrimPrefix(line, "\ufeff"), false
		}
		if line == "" {
			if has || name != "" { // browsers ignore events without data, but for testing they matter
				e := payload("in", []byte(data.String()), false)
				e.Event, e.ID = or(name, "message"), last
				push(e)
			}
			name, has = "", false
			data.Reset()
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		switch field {
		case "":
			c, cut := text([]byte(value))
			push(Event{Type: "comment", Dir: "in", Data: c, Size: len(value), Truncated: cut})
		case "data":
			if has {
				data.WriteByte('\n')
			}
			if data.Len()+len(value) > maxMessage {
				return errLong
			}
			data.WriteString(value)
			has = true
		case "event":
			name = value
		case "id":
			if !strings.Contains(value, "\x00") {
				last = value
			}
		}
	}
}

type sseConn struct{ s *Session }

func (sseConn) send(context.Context, Message) (int, error) {
	return 0, model.Errf(400, "This connection only receives")
}
func (sseConn) ping(context.Context) error { return model.Errf(400, "Only WebSockets can be pinged") }
func (sseConn) end() error                 { return model.Errf(400, "Only gRPC streams can be ended") }
func (c sseConn) close(int, string)        { c.s.cancel(nil) }
