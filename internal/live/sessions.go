// Package live holds the open connections of the page: WebSockets, event streams and gRPC calls.
// The server keeps them, not the browser, so that own headers, auth and TLS settings work.
package live

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"apistorm/internal/model"
)

const (
	maxEvents = 1000      // kept per connection
	maxText   = 256 << 10 // of one message
	maxLog    = 16 << 20  // of all messages of a connection
	maxOpen   = 200       // connections at the same time
	maxBatch  = 200       // events sent to the page at once
	batchTime = 40 * time.Millisecond
	keepFor   = 10 * time.Minute // a closed connection can still be read this long
	idleFor   = 5 * time.Minute  // an open one ends this long after its owner closed the page
	dialTime  = 15 * time.Second
)

// Event is one line of the log of a connection. Which fields are set depends on Type.
type Event struct {
	N         int               `json:"n"`
	At        time.Time         `json:"at"`
	T         int64             `json:"t"`    // ms since the connection was started
	Type      string            `json:"type"` // open message ping pong comment headers half-close error close
	Dir       string            `json:"dir,omitempty"`
	Data      string            `json:"data,omitempty"`
	Binary    bool              `json:"binary,omitempty"` // data is base64
	Size      int               `json:"size"`
	Truncated bool              `json:"truncated,omitempty"`
	Event     string            `json:"event,omitempty"` // event streams
	ID        string            `json:"id,omitempty"`
	Info      *Info             `json:"info,omitempty"`
	Code      *int              `json:"code,omitempty"`
	Status    string            `json:"status,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	Message   string            `json:"message,omitempty"`
	Headers   map[string]string `json:"headers,omitempty"`
	Trailers  map[string]string `json:"trailers,omitempty"`
	Details   []json.RawMessage `json:"details,omitempty"`
	TimeMs    float64           `json:"timeMs,omitempty"`
}

// Info describes an opened connection.
type Info struct {
	Protocol        string      `json:"protocol,omitempty"`
	Status          int         `json:"status,omitempty"`
	Headers         [][2]string `json:"headers,omitempty"`
	HandshakeMs     *float64    `json:"handshakeMs,omitempty"`
	ConnectMs       *float64    `json:"connectMs,omitempty"`
	ContentType     string      `json:"contentType,omitempty"`
	Method          string      `json:"method,omitempty"`
	ClientStreaming bool        `json:"clientStreaming,omitempty"`
	ServerStreaming bool        `json:"serverStreaming,omitempty"`
}

type Counts struct {
	In  int `json:"in"`
	Out int `json:"out"`
}

// conn is what a protocol can do. Actions it lacks give an error.
type conn interface {
	send(ctx context.Context, m Message) (size int, err error) // logs the message before it leaves, so that a fast answer comes after it
	ping(ctx context.Context) error
	end() error
	close(code int, reason string)
}

// Message is what the user sends: text, base64 bytes, or JSON for gRPC.
type Message struct {
	Data   string          `json:"data"`
	Binary bool            `json:"binary"`
	JSON   json.RawMessage `json:"json"` // an object, or a string with JSON in it
}

// Update goes to the page. Skipped counts events that were left out because there were too many.
type Update struct {
	ID       string  `json:"id"`
	ClientID string  `json:"clientId"`
	State    string  `json:"state"`
	Counts   Counts  `json:"counts"`
	Events   []Event `json:"events"`
	Skipped  int     `json:"skipped,omitempty"`
}

type Session struct {
	ID       string    `json:"id"`
	Kind     string    `json:"kind"`
	Name     string    `json:"name"`
	URL      string    `json:"url"`
	State    string    `json:"state"` // connecting open closed error
	OpenedAt time.Time `json:"openedAt"`
	Counts   Counts    `json:"counts"`
	Log      []Event   `json:"log,omitempty"`

	m        *Manager
	user     string
	clientID string
	conn     conn
	ctx      context.Context
	cancel   context.CancelCauseFunc

	mu      sync.Mutex
	n       int
	bytes   int
	pending []Event
	skipped int
	timer   bool
	closed  time.Time
	used    time.Time
}

type Manager struct {
	Emit   func(user string, u Update)
	Online func(user string) bool // has the page open

	ctx   context.Context
	mu    sync.Mutex
	m     map[string]*Session
	wg    sync.WaitGroup
	conns channels
	specs specs
}

// New returns a manager whose connections all end with ctx.
func New(ctx context.Context, emit func(string, Update), online func(string) bool) *Manager {
	m := &Manager{Emit: emit, Online: online, ctx: ctx, m: map[string]*Session{}}
	m.wg.Go(func() {
		t := time.NewTicker(30 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				m.conns.sweep(0)
				return
			case now := <-t.C:
				m.sweep(now)
				m.conns.sweep(keepFor)
			}
		}
	})
	return m
}

// Wait returns when every connection has ended, after ctx is done.
func (m *Manager) Wait() { m.wg.Wait() }

func (m *Manager) sweep(now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	for id, s := range m.m {
		s.mu.Lock()
		switch {
		case !s.closed.IsZero():
			if now.Sub(s.closed) > keepFor {
				delete(m.m, id)
			}
		case m.Online(s.user):
			s.used = now
		case now.Sub(s.used) > idleFor:
			s.cancel(model.Errf(410, "closed because the page is no longer open"))
		}
		s.mu.Unlock()
	}
}

func (m *Manager) List(user string) []*Session {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := []*Session{}
	for _, s := range m.m {
		if s.user == user {
			c := s.copy()
			c.Log = nil
			out = append(out, c)
		}
	}
	return out
}

func (m *Manager) get(user, id string) (*Session, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.m[id]
	if s == nil || s.user != user {
		return nil, model.Errf(404, "This connection no longer exists")
	}
	s.mu.Lock()
	s.used = time.Now()
	s.mu.Unlock()
	return s, nil
}

func (m *Manager) Get(user, id string) (*Session, error) {
	s, err := m.get(user, id)
	if err != nil {
		return nil, err
	}
	return s.copy(), nil
}

func (s *Session) copy() *Session {
	s.mu.Lock()
	defer s.mu.Unlock()
	return &Session{ID: s.ID, Kind: s.Kind, Name: s.Name, URL: s.URL, State: s.State, OpenedAt: s.OpenedAt, Counts: s.Counts, Log: append([]Event{}, s.Log...)}
}

// Opening says who opens a connection and how it is shown.
type Opening struct{ User, ClientID, Name string }

func (m *Manager) create(kind, url string, o Opening) (*Session, error) {
	now := time.Now()
	s := &Session{ID: model.UUID(), Kind: kind, Name: o.Name, URL: url, State: "connecting", OpenedAt: now, m: m, user: o.User, clientID: o.ClientID, used: now}
	s.ctx, s.cancel = context.WithCancelCause(m.ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.ctx.Err() != nil {
		return nil, model.Errf(503, "ApiStorm is closing")
	}
	open := 0
	for _, x := range m.m {
		x.mu.Lock()
		if x.closed.IsZero() {
			open++
		}
		x.mu.Unlock()
	}
	if open >= maxOpen {
		s.cancel(nil)
		return nil, model.Errf(429, "There are already %d open connections. Close some first", open)
	}
	m.m[s.ID] = s
	m.wg.Add(1) // until finish or drop
	return s, nil
}

// drop removes a connection that could not be opened.
func (s *Session) drop() {
	s.cancel(nil)
	s.m.mu.Lock()
	delete(s.m.m, s.ID)
	s.m.mu.Unlock()
	s.m.wg.Done()
}

func text(b []byte) (string, bool) {
	if len(b) > maxText {
		return strings.ToValidUTF8(string(b[:maxText]), ""), true
	}
	return string(b), false
}

func payload(dir string, b []byte, binary bool) Event {
	e := Event{Type: "message", Dir: dir, Size: len(b), Binary: binary}
	if binary {
		e.Truncated = len(b) > maxText
		e.Data = base64.StdEncoding.EncodeToString(b[:min(len(b), maxText)])
	} else {
		e.Data, e.Truncated = text(b)
	}
	return e
}

// sending logs a message and then sends it.
func (s *Session) sending(e Event, send func() error) (int, error) {
	s.push(e)
	if err := send(); err != nil {
		s.push(Event{Type: "error", Message: err.Error()})
		return 0, err
	}
	return e.Size, nil
}

func (s *Session) push(e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.add(e)
}

// add needs the lock.
func (s *Session) add(e Event) {
	s.n++
	e.N, e.At = s.n, time.Now()
	e.T = e.At.Sub(s.OpenedAt).Milliseconds()
	if e.Type == "message" {
		if e.Dir == "in" {
			s.Counts.In++
		} else {
			s.Counts.Out++
		}
	}
	s.Log = append(s.Log, e)
	s.bytes += len(e.Data)
	drop := 0
	for len(s.Log)-drop > maxEvents || s.bytes > maxLog && drop < len(s.Log)-1 {
		s.bytes -= len(s.Log[drop].Data)
		drop++
	}
	s.Log = s.Log[drop:]
	// a busy connection must not flood the page: events are sent in groups
	s.pending = append(s.pending, e)
	if n := len(s.pending) - maxBatch; n > 0 {
		s.pending, s.skipped = s.pending[n:], s.skipped+n
	}
	if !s.timer {
		s.timer = true
		time.AfterFunc(batchTime, s.flush)
	}
}

func (s *Session) flush() {
	s.mu.Lock()
	u := Update{ID: s.ID, ClientID: s.clientID, State: s.State, Counts: s.Counts, Events: s.pending, Skipped: s.skipped}
	s.pending, s.skipped, s.timer = nil, 0, false
	s.mu.Unlock()
	s.m.Emit(s.user, u)
}

func (s *Session) opened(c conn, info *Info) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.conn, s.State = c, "open"
	s.add(Event{Type: "open", Info: info})
}

func (s *Session) finish(state string, e Event) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed.IsZero() {
		return
	}
	s.State, s.closed = state, time.Now()
	if e.Type = "close"; state == "error" {
		e.Type = "error"
	}
	s.add(e)
	s.cancel(nil)
	s.m.wg.Done()
}

/* ---------------------------------------------------------------- actions */

func (m *Manager) open(user, id string) (*Session, error) {
	s, err := m.get(user, id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.State != "open" {
		return nil, model.Errf(409, "The connection is not open")
	}
	return s, nil
}

func (m *Manager) Send(user, id string, msg Message) (int, error) {
	s, err := m.open(user, id)
	if err != nil {
		return 0, err
	}
	return s.conn.send(s.ctx, msg)
}

func (m *Manager) Ping(user, id string) error {
	s, err := m.open(user, id)
	if err != nil {
		return err
	}
	return s.conn.ping(s.ctx)
}

// End tells a gRPC server that no more messages follow.
func (m *Manager) End(user, id string) error {
	s, err := m.open(user, id)
	if err != nil {
		return err
	}
	if err := s.conn.end(); err != nil {
		return err
	}
	s.push(Event{Type: "half-close", Dir: "out"})
	return nil
}

func (m *Manager) Close(user, id string, code int, reason string) error {
	s, err := m.get(user, id)
	if err != nil {
		return nil // closed long ago
	}
	s.mu.Lock()
	open := s.State == "open"
	s.mu.Unlock()
	if open {
		s.conn.close(code, reason)
	}
	return nil
}

func since(t time.Time) *float64 {
	f := float64(time.Since(t).Microseconds()/10) / 100
	return &f
}
