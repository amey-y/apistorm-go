package server

import (
	"cmp"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"apistorm/internal/convert"
	"apistorm/internal/engine"
	"apistorm/internal/hooks"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/store"
)

// Listener is one more port that receives callbacks.
type Listener struct {
	ID         string `json:"id"`
	Rev        int64  `json:"rev,omitempty"`
	Name       string `json:"name"`
	Port       int    `json:"port"`
	Host       string `json:"host"`
	DefaultBin string `json:"defaultBin"`
	PublicBase string `json:"publicBase"`
	Enabled    *bool  `json:"enabled"`
	CreatedAt  string `json:"createdAt"`
}

func (l *Listener) base() string {
	if l.PublicBase != "" {
		return strings.TrimSuffix(l.PublicBase, "/")
	}
	return "http://localhost:" + strconv.Itoa(l.Port)
}

type liveMock struct {
	cfg hooks.Mock
	srv *hooks.MockServer // nil while stopped
}

// receivers are the callback receiver, the listener ports and the mock servers.
type receivers struct {
	hub   *hooks.Hub
	ports *hooks.Ports
	rec   *recorder

	busy sync.Mutex // one change at a time

	mu        sync.Mutex
	listeners map[string]*Listener
	mocks     map[string]*liveMock
	cbPort    int
	cbErr     string
	lastFail  time.Time
}

const primary = "primary"

/* --------------------------------------------------------------- recording */

// recorder stores captures in batches, so that a flood of callbacks does not slow down the receiver.
type recorder struct {
	s      *Server
	mu     sync.Mutex
	list   []*hooks.Capture
	size   int
	lost   int
	counts map[string]int64
	wmu    sync.Mutex // one writer at a time
	stop   chan struct{}
	done   chan struct{}
}

const (
	maxWaiting = 64 << 20
	mockItems  = 500
	perEvent   = 50
)

func newRecorder(s *Server) (*recorder, error) {
	n, err := s.st.CountByOwner("callback")
	r := &recorder{s: s, counts: n, stop: make(chan struct{}), done: make(chan struct{})}
	return r, err
}

func (r *recorder) add(c *hooks.Capture) {
	n := len(c.Body) + 1000
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.size+n > maxWaiting {
		r.lost++
		return
	}
	r.list, r.size = append(r.list, c), r.size+n
}

func (r *recorder) loop() {
	defer close(r.done)
	t := time.NewTicker(200 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.stop:
			r.flush()
			return
		case <-t.C:
			r.flush()
		}
	}
}

func brief(c *hooks.Capture) *hooks.Capture {
	x := *c
	x.Headers, x.Body, x.Query, x.Path = nil, "", nil, hider{}.text(c.Path)
	return &x
}

type binNews struct {
	Bin      string           `json:"bin"`
	Count    int64            `json:"count"`
	Added    int              `json:"added"`
	Captures []*hooks.Capture `json:"captures"` // the newest ones, without contents
}

func (r *recorder) flush() {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	r.mu.Lock()
	list, lost := r.list, r.lost
	r.list, r.size, r.lost = nil, 0, 0
	r.mu.Unlock()
	if lost > 0 {
		r.s.cfg.Log(fmt.Sprintf("%d callbacks were answered but not recorded, because they arrived faster than they could be stored", lost))
	}
	if len(list) == 0 {
		return
	}
	entries := make([]store.Entry, len(list))
	news := map[string]*binNews{}
	var order []*binNews
	for i, c := range list {
		b := brief(c)
		entries[i] = store.Entry{Kind: "callback", ID: c.ID, Owner: c.Bin, At: c.At.UnixMilli(), Body: body(b), Detail: body(c)}
		n := news[c.Bin]
		if n == nil {
			n = &binNews{Bin: c.Bin}
			news[c.Bin] = n
			order = append(order, n)
		}
		n.Added++
		n.Captures = append(n.Captures, b)
	}
	if err := r.s.st.AddEntries(entries); err != nil {
		r.s.cfg.Log("cannot store callbacks: " + err.Error())
		return
	}
	for _, n := range order {
		limit := mockItems
		if b := r.s.rcv.hub.Bin(n.Bin); b != nil {
			limit = b.MaxItems
		}
		r.mu.Lock()
		r.counts[n.Bin] += int64(n.Added)
		have := r.counts[n.Bin]
		r.mu.Unlock()
		if have > int64(limit) {
			gone, err := r.s.st.DeleteEntries(store.Prune{Kind: "callback", Owner: n.Bin, KeepNewest: limit})
			if err != nil {
				r.s.cfg.Log("cannot delete old callbacks: " + err.Error())
			}
			r.mu.Lock()
			r.counts[n.Bin] -= gone
			have = r.counts[n.Bin]
			r.mu.Unlock()
		}
		n.Count = have
		if extra := len(n.Captures) - perEvent; extra > 0 {
			n.Captures = n.Captures[extra:]
		}
	}
	r.s.hub.emit("", "callbacks", ok{"bins": order})
}

func (r *recorder) recount() {
	r.wmu.Lock()
	defer r.wmu.Unlock()
	n, err := r.s.st.CountByOwner("callback")
	if err != nil {
		return
	}
	r.mu.Lock()
	r.counts = n
	r.mu.Unlock()
}

func (r *recorder) count(bin string) int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.counts[bin]
}

func (r *recorder) close() { close(r.stop); <-r.done }

/* ------------------------------------------------------------------- start */

func (s *Server) startReceivers() error {
	rec, err := newRecorder(s)
	if err != nil {
		return err
	}
	x := &receivers{hub: hooks.NewHub(), ports: hooks.NewPorts(), rec: rec, listeners: map[string]*Listener{}, mocks: map[string]*liveMock{}}
	s.rcv = x
	x.hub.Save = rec.add
	x.hub.Received = func(status int) { s.traffic.add("callbacks", status, 1) }
	x.hub.Served = func(mock string, status int) { s.traffic.add("mock:"+mock, status, 1) }
	x.hub.Created = func(b *hooks.Bin) {
		if _, err := s.st.Put(store.Put{Kind: "bin", ID: b.ID, Name: b.Name, By: "callback receiver", Body: body(b)}); err != nil {
			s.cfg.Log("cannot store a new bin: " + err.Error())
		}
		s.hub.emit("", "bins-changed", ok{})
	}
	x.hub.Fail = func(where string, err error) {
		x.mu.Lock()
		quiet := time.Since(x.lastFail) < 5*time.Second
		if !quiet {
			x.lastFail = time.Now()
		}
		x.mu.Unlock()
		if !quiet {
			s.cfg.Log(where + ": " + err.Error())
			s.hub.emit("", "mock-problem", ok{"text": where + ": " + hider{}.text(err.Error())})
		}
	}
	go rec.loop()
	if err := x.ports.Open(primary, s.cfg.CBHost, s.cfg.CBPort, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { x.hub.Receive(w, r, "", "") })); err != nil {
		// the page works without it, and another instance may use the same port
		x.cbErr = err.Error()
		s.cfg.Log("the callback receiver is not running: " + err.Error() + ". Choose another port with --cb-port")
		x.cbPort = s.cfg.CBPort
	} else {
		x.cbPort = x.ports.Port(primary)
	}
	s.cfg.CBPort = x.cbPort
	return s.loadReceivers()
}

// loadReceivers brings the running bins, listeners and mocks in line with what is stored.
func (s *Server) loadReceivers() error {
	x := s.rcv
	x.busy.Lock()
	defer x.busy.Unlock()
	docs, err := s.st.List("bin", "")
	if err != nil {
		return err
	}
	for _, d := range docs {
		b := hooks.NewBin(d.ID)
		if err := json.Unmarshal(d.Body, b); err != nil {
			return err
		}
		if b.ID = d.ID; b.Check() == nil {
			x.hub.SetBin(b)
		}
	}
	if docs, err = s.st.List("listener", ""); err != nil {
		return err
	}
	for _, d := range docs {
		l := &Listener{}
		if err := json.Unmarshal(d.Body, l); err != nil {
			return err
		}
		l.ID, l.Rev = d.ID, d.Rev
		x.setListener(l)
	}
	if docs, err = s.st.List("mock", ""); err != nil {
		return err
	}
	for _, d := range docs {
		m := &hooks.Mock{}
		if err := json.Unmarshal(d.Body, m); err != nil {
			return err
		}
		m.ID, m.Rev = d.ID, d.Rev
		if m.Check() == nil {
			x.setMock(*m)
		}
	}
	s.selfHosts()
	return nil
}

func (x *receivers) close() {
	x.ports.CloseAll()
	x.mu.Lock()
	var stop []*hooks.MockServer
	for _, m := range x.mocks {
		if m.srv != nil {
			stop = append(stop, m.srv)
		}
	}
	x.mu.Unlock()
	for _, m := range stop {
		m.Close()
	}
	x.hub.Close()
	x.rec.close()
}

func on(b *bool) bool { return b == nil || *b }

// setListener starts, moves or stops a listener. The caller holds busy.
func (x *receivers) setListener(l *Listener) {
	x.mu.Lock()
	x.listeners[l.ID] = l
	x.mu.Unlock()
	id := "listener:" + l.ID
	x.ports.Close(id) // the handler belongs to the old name and bin
	if on(l.Enabled) {
		_ = x.ports.Open(id, l.Host, l.Port, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { x.hub.Receive(w, r, l.DefaultBin, l.Name) }))
	}
}

// setMock starts, changes or stops a mock server. The caller holds busy.
func (x *receivers) setMock(m hooks.Mock) {
	x.mu.Lock()
	cur := x.mocks[m.ID]
	if cur == nil {
		cur = &liveMock{}
		x.mocks[m.ID] = cur
	}
	cur.cfg = m
	srv := cur.srv
	x.mu.Unlock()
	id := "mock:" + m.ID
	if !on(m.Enabled) {
		x.stopMock(m.ID)
		return
	}
	if srv == nil {
		srv = hooks.NewMock(x.hub, m)
	} else {
		srv.Set(m)
	}
	if x.ports.Open(id, m.Host, m.Port, srv) != nil {
		srv.Close()
		srv = nil
	}
	x.mu.Lock()
	cur.srv = srv
	x.mu.Unlock()
}

func (x *receivers) stopMock(id string) {
	x.ports.Close("mock:" + id)
	x.mu.Lock()
	var srv *hooks.MockServer
	if m := x.mocks[id]; m != nil {
		srv, m.srv = m.srv, nil
	}
	x.mu.Unlock()
	if srv != nil {
		srv.Close()
	}
}

// selfHosts tells the engine which addresses are ours, so that a request is not taken for its own callback.
func (s *Server) selfHosts() {
	var out []string
	for _, p := range s.rcv.ports.Numbers() {
		for _, h := range []string{"localhost", "127.0.0.1", "[::1]"} {
			out = append(out, h+":"+strconv.Itoa(p))
		}
	}
	add := func(base string) {
		if u, err := url.Parse(base); err == nil && u.Host != "" {
			out = append(out, u.Host)
		}
	}
	if set, err := s.settings(); err == nil {
		add(set.PublicCallbackBase)
	}
	s.rcv.mu.Lock()
	for _, l := range s.rcv.listeners {
		add(l.PublicBase)
	}
	s.rcv.mu.Unlock()
	engine.SetSelfHosts(out)
}

func (s *Server) callbackBase(set Settings) func(string) string {
	base := strings.TrimSuffix(cmp.Or(s.cfg.CallbackBase, set.PublicCallbackBase), "/")
	if base == "" {
		base = "http://localhost:" + strconv.Itoa(s.cfg.CBPort)
	}
	return func(bin string) string {
		if bin == "" || s.rcv == nil {
			return base
		}
		s.rcv.mu.Lock()
		defer s.rcv.mu.Unlock()
		for _, l := range s.rcv.listeners {
			if l.DefaultBin == bin {
				if running, _ := s.rcv.ports.State("listener:" + l.ID); running {
					return l.base()
				}
			}
		}
		return base
	}
}

/* ------------------------------------------------------------------ routes */

// merged is a stored document with the sent fields replaced.
func (s *Server) merged(c *call, kind string, v any) error {
	d, err := s.st.Get(kind, c.id())
	if err != nil {
		return err
	}
	var patch, cur map[string]json.RawMessage
	if err := c.read(&patch); err != nil {
		return err
	}
	if err := json.Unmarshal(d.Body, &cur); err != nil {
		return err
	}
	for k, x := range patch {
		cur[k] = x
	}
	if err := json.Unmarshal(body(cur), v); err != nil {
		return model.Errf(400, "Invalid value: %v", err)
	}
	return nil
}

func (s *Server) save(c *call, kind, id, name string, v any, rev int64) (int64, error) {
	d, err := s.st.Put(store.Put{Kind: kind, ID: id, Name: name, By: c.user.Name, Body: body(v), Rev: rev})
	if err != nil {
		return 0, err
	}
	return d.Rev, nil
}

func (s *Server) drop(c *call, kind string) error {
	d, err := s.st.Get(kind, c.id())
	if err != nil {
		return err
	}
	return s.st.Delete(kind, d.ID, nameOf(d.Body), c.user.Name, "")
}

type binView struct {
	*hooks.Bin
	Count int64 `json:"count"`
	Mock  bool  `json:"mock,omitempty"`
}

type listenerView struct {
	*Listener
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
}

type mockView struct {
	hooks.Mock
	Running bool   `json:"running"`
	Error   string `json:"error,omitempty"`
	BaseURL string `json:"baseUrl"`
	Bin     string `json:"bin"`
}

func (s *Server) listenerViews() []listenerView {
	out := []listenerView{}
	s.rcv.mu.Lock()
	for _, l := range s.rcv.listeners {
		out = append(out, listenerView{Listener: l})
	}
	s.rcv.mu.Unlock()
	for i := range out {
		out[i].Running, out[i].Error = s.rcv.ports.State("listener:" + out[i].ID)
	}
	slices.SortFunc(out, func(a, b listenerView) int { return a.Port - b.Port })
	return out
}

func (s *Server) mockViews() []mockView {
	out := []mockView{}
	s.rcv.mu.Lock()
	for _, m := range s.rcv.mocks {
		out = append(out, mockView{Mock: m.cfg, BaseURL: m.cfg.Base(), Bin: "mock-" + m.cfg.ID})
	}
	s.rcv.mu.Unlock()
	for i := range out {
		out[i].Running, out[i].Error = s.rcv.ports.State("mock:" + out[i].ID)
	}
	slices.SortFunc(out, func(a, b mockView) int { return strings.Compare(a.Name+a.ID, b.Name+b.ID) })
	return out
}

func find[T any](l []T, is func(T) bool) (any, error) {
	if i := slices.IndexFunc(l, is); i >= 0 {
		return l[i], nil
	}
	return nil, store.ErrNotFound
}

func (s *Server) hookRoutes() {
	x := s.rcv
	lock := func(fn func(*call) (any, error)) func(*call) (any, error) {
		return func(c *call) (any, error) {
			x.busy.Lock()
			defer x.busy.Unlock()
			return fn(c)
		}
	}

	/* bins */
	s.route("GET /api/bins", store.Viewer, func(c *call) (any, error) {
		x.rec.flush()
		bins := []binView{}
		for _, b := range x.hub.Bins() {
			bins = append(bins, binView{Bin: b, Count: x.rec.count(b.ID)})
		}
		slices.SortFunc(bins, func(a, b binView) int {
			if (a.ID == "default") != (b.ID == "default") {
				if a.ID == "default" {
					return -1
				}
				return 1
			}
			return strings.Compare(a.Name+a.ID, b.Name+b.ID)
		})
		for _, m := range s.mockViews() {
			b := hooks.NewBin(m.Bin)
			b.Name, b.MaxItems = "Mock: "+m.Name, mockItems
			bins = append(bins, binView{Bin: b, Count: x.rec.count(m.Bin), Mock: true})
		}
		set, err := s.settings()
		return ok{"bins": bins, "base": s.callbackBase(set)(""), "error": x.cbErr, "listeners": s.listenerViews()}, err
	})
	s.route("POST /api/bins", store.Editor, lock(func(c *call) (any, error) {
		var raw json.RawMessage
		var id struct{ ID string }
		if err := c.read(&raw); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(raw, &id)
		b := hooks.NewBin(strings.TrimSpace(id.ID))
		if err := json.Unmarshal(raw, b); err != nil {
			return nil, model.Errf(400, "Invalid value: %v", err)
		}
		b.ID = strings.TrimSpace(id.ID)
		if err := b.Check(); err != nil {
			return nil, err
		}
		if x.hub.Bin(b.ID) != nil || strings.HasPrefix(b.ID, "mock-") {
			return nil, model.Errf(409, "The bin %q already exists", b.ID)
		}
		if _, err := s.save(c, "bin", b.ID, b.Name, b, 0); err != nil {
			return nil, err
		}
		x.hub.SetBin(b)
		s.hub.emit("", "bins-changed", ok{})
		return b, nil
	}))
	s.route("PUT /api/bins/{id}", store.Editor, lock(func(c *call) (any, error) {
		cur := x.hub.Bin(c.id())
		if cur == nil {
			return nil, store.ErrNotFound
		}
		var patch, all map[string]json.RawMessage
		if err := c.read(&patch); err != nil {
			return nil, err
		}
		_ = json.Unmarshal(body(cur), &all) // the default bin is stored only after a change
		for k, v := range patch {
			all[k] = v
		}
		b := &hooks.Bin{}
		if err := json.Unmarshal(body(all), b); err != nil {
			return nil, model.Errf(400, "Invalid value: %v", err)
		}
		b.ID = c.id()
		if err := b.Check(); err != nil {
			return nil, err
		}
		if _, err := s.save(c, "bin", b.ID, b.Name, b, 0); err != nil {
			return nil, err
		}
		x.hub.SetBin(b)
		s.hub.emit("", "bins-changed", ok{})
		return b, nil
	}))
	s.route("DELETE /api/bins/{id}", store.Editor, lock(func(c *call) (any, error) {
		if x.hub.Bin(c.id()) == nil {
			return nil, store.ErrNotFound
		}
		if err := s.drop(c, "bin"); err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, err
		}
		x.hub.RemoveBin(c.id())
		return s.clearBin(c)
	}))
	s.route("GET /api/bins/{id}/items", store.Viewer, func(c *call) (any, error) {
		x.rec.flush()
		n, _ := strconv.Atoi(c.query("limit"))
		list, err := s.st.Entries("callback", c.id(), min(max(n, 0)+1000*b2i(n <= 0), 5000))
		if err != nil {
			return nil, err
		}
		out := []json.RawMessage{}
		for _, e := range list {
			out = append(out, e.Body)
		}
		return out, nil
	})
	s.route("GET /api/bins/{id}/items/{item}", store.Viewer, func(c *call) (any, error) {
		x.rec.flush()
		e, err := s.st.Entry("callback", c.r.PathValue("item"))
		if err != nil || e.Owner != c.id() {
			return nil, store.ErrNotFound
		}
		return s.capture(c, e.Detail)
	})
	s.route("GET /api/bins/{id}/export", store.Viewer, func(c *call) (any, error) {
		x.rec.flush()
		list, err := s.st.Entries("callback", c.id(), 5000)
		if err != nil {
			return nil, err
		}
		out := []*hooks.Capture{}
		size := 0
		for _, e := range list {
			d, err := s.st.Entry("callback", e.ID)
			if err != nil {
				continue // deleted meanwhile
			}
			v, err := s.capture(c, d.Detail)
			if err != nil {
				return nil, err
			}
			out = append(out, v)
			if size += len(d.Detail); size > 100<<20 {
				break
			}
		}
		c.download("callbacks-"+c.id()+".json", "application/json", ojson.Pretty(out))
		return nil, nil
	})
	s.route("DELETE /api/bins/{id}/items", store.Editor, s.clearBin)
	s.route("POST /api/test-callback", store.Editor, s.testCallback)

	/* listeners */
	s.route("GET /api/listeners", store.Viewer, func(*call) (any, error) { return s.listenerViews(), nil })
	listener := func(c *call, l *Listener, id string) (any, error) {
		if l.Host == "" {
			l.Host = "127.0.0.1"
		}
		if l.Port < 1 || l.Port > 65535 {
			return nil, model.Errf(400, "The port must be between 1 and 65535")
		}
		if l.Name = strings.TrimSpace(l.Name); l.Name == "" {
			l.Name = "Port " + strconv.Itoa(l.Port)
		}
		if l.DefaultBin != "" {
			if err := (&hooks.Bin{ID: l.DefaultBin}).Check(); err != nil {
				return nil, err
			}
		}
		if err := httpAddress("The public base URL", l.PublicBase); err != nil {
			return nil, err
		}
		rev := l.Rev
		l.ID, l.Rev = id, 0
		var err error
		if l.Rev, err = s.save(c, "listener", id, l.Name, l, rev); err != nil {
			return nil, err
		}
		if l.DefaultBin != "" {
			x.hub.Ensure(l.DefaultBin)
		}
		x.setListener(l)
		s.selfHosts()
		s.hub.emit("", "listeners-changed", ok{})
		return find(s.listenerViews(), func(v listenerView) bool { return v.ID == id })
	}
	s.route("POST /api/listeners", store.Editor, lock(func(c *call) (any, error) {
		l := &Listener{}
		if err := c.read(l); err != nil {
			return nil, err
		}
		l.Rev, l.CreatedAt = 0, time.Now().UTC().Format(time.RFC3339)
		return listener(c, l, model.UUID())
	}))
	s.route("PUT /api/listeners/{id}", store.Editor, lock(func(c *call) (any, error) {
		l := &Listener{}
		if err := s.merged(c, "listener", l); err != nil {
			return nil, err
		}
		return listener(c, l, c.id())
	}))
	s.route("DELETE /api/listeners/{id}", store.Editor, lock(func(c *call) (any, error) {
		if err := s.drop(c, "listener"); err != nil {
			return nil, err
		}
		x.ports.Close("listener:" + c.id())
		x.mu.Lock()
		delete(x.listeners, c.id())
		x.mu.Unlock()
		s.selfHosts()
		s.hub.emit("", "listeners-changed", ok{})
		return nil, nil
	}))
	for word, enable := range map[string]bool{"start": true, "stop": false} {
		s.route("POST /api/listeners/{id}/"+word, store.Editor, lock(func(c *call) (any, error) {
			l := &Listener{}
			if err := s.merged(c, "listener", l); err != nil {
				return nil, err
			}
			l.Enabled = model.Bool(enable)
			return listener(c, l, c.id())
		}))
	}

	/* mocks */
	s.route("GET /api/mocks", store.Viewer, func(*call) (any, error) { return s.mockViews(), nil })
	s.route("POST /api/mocks", store.Editor, lock(func(c *call) (any, error) {
		m := &hooks.Mock{}
		if err := c.read(m); err != nil {
			return nil, err
		}
		return s.saveMock(c, m, "")
	}))
	s.route("PUT /api/mocks/{id}", store.Editor, lock(func(c *call) (any, error) {
		m := &hooks.Mock{}
		if err := s.merged(c, "mock", m); err != nil {
			return nil, err
		}
		return s.saveMock(c, m, c.id())
	}))
	s.route("DELETE /api/mocks/{id}", store.Editor, lock(func(c *call) (any, error) {
		if err := s.drop(c, "mock"); err != nil {
			return nil, err
		}
		x.stopMock(c.id())
		x.mu.Lock()
		delete(x.mocks, c.id())
		x.mu.Unlock()
		s.selfHosts()
		if _, err := s.st.DeleteEntries(store.Prune{Kind: "callback", Owner: "mock-" + c.id(), All: true}); err != nil {
			return nil, err
		}
		x.rec.recount()
		s.traffic.forget("mock:" + c.id())
		s.hub.emit("", "mocks-changed", ok{})
		return nil, nil
	}))
	for word, enable := range map[string]bool{"start": true, "stop": false} {
		s.route("POST /api/mocks/{id}/"+word, store.Editor, lock(func(c *call) (any, error) {
			m := &hooks.Mock{}
			if err := s.merged(c, "mock", m); err != nil {
				return nil, err
			}
			m.Enabled = model.Bool(enable)
			return s.saveMock(c, m, c.id())
		}))
	}
	s.route("POST /api/mocks/from-openapi", store.Editor, lock(s.mockFromOpenAPI))
	s.route("POST /api/mocks/sms", store.Editor, lock(s.mockSMS))
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func httpAddress(what, s string) error {
	if s == "" {
		return nil
	}
	if u, err := url.Parse(s); err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
		return model.Errf(400, "%s must start with http:// or https://", what)
	}
	return nil
}

// capture is a received callback as the user may see it.
func (s *Server) capture(c *call, detail []byte) (*hooks.Capture, error) {
	v := &hooks.Capture{}
	if err := json.Unmarshal(detail, v); err != nil {
		return nil, err
	}
	if c.user.Can(store.Editor) {
		return v, nil
	}
	h, err := s.hider()
	if err != nil {
		return nil, err
	}
	hdr := make([]engine.Header, len(v.Headers))
	for i, k := range v.Headers {
		hdr[i] = k
	}
	h.headers(hdr)
	for i, k := range hdr {
		v.Headers[i] = k
	}
	for k, x := range v.Query {
		if v.Query[k] = h.text(x); secretName.MatchString(k) {
			v.Query[k] = masked
		}
	}
	v.Path, v.Body = h.text(v.Path), h.text(v.Body)
	return v, nil
}

func (s *Server) clearBin(c *call) (any, error) {
	s.rcv.rec.flush()
	n, err := s.st.DeleteEntries(store.Prune{Kind: "callback", Owner: c.id(), All: true})
	s.rcv.rec.recount()
	s.hub.emit("", "bins-changed", ok{})
	return ok{"deleted": n}, err
}

func (s *Server) testCallback(c *call) (any, error) {
	var b struct {
		Bin, Path, Body string
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if b.Bin == "" {
		b.Bin = "default"
	}
	if s.rcv.cbErr != "" {
		return nil, model.Errf(409, "The callback receiver is not running: %s", s.rcv.cbErr)
	}
	addr := fmt.Sprintf("http://127.0.0.1:%d/cb/%s/%s", s.cfg.CBPort, url.PathEscape(b.Bin), strings.TrimPrefix(b.Path, "/"))
	kind := "text/plain"
	if json.Valid([]byte(b.Body)) {
		kind = "application/json"
	}
	r, err := (&http.Client{Timeout: 2 * time.Minute}).Post(addr, kind, strings.NewReader(b.Body))
	if err != nil {
		return nil, model.Errf(502, "%v", err)
	}
	defer r.Body.Close()
	return ok{"status": r.StatusCode}, nil
}

/* ------------------------------------------------------------------- mocks */

func (s *Server) saveMock(c *call, m *hooks.Mock, id string) (any, error) {
	if m.Host == "" {
		m.Host = "127.0.0.1"
		if !loopback(s.cfg.CBHost) { // a shared server
			m.Host = s.cfg.CBHost
		}
	}
	if err := m.Check(); err != nil {
		return nil, err
	}
	if err := httpAddress("The public base URL", m.PublicBase); err != nil {
		return nil, err
	}
	rev := m.Rev
	if id == "" {
		id, rev, m.CreatedAt = model.UUID(), 0, time.Now().UTC().Format(time.RFC3339)
	}
	m.ID, m.Rev = id, 0
	var err error
	if m.Rev, err = s.save(c, "mock", id, m.Name, m, rev); err != nil {
		return nil, err
	}
	s.rcv.setMock(*m)
	s.selfHosts()
	s.hub.emit("", "mocks-changed", ok{})
	return find(s.mockViews(), func(v mockView) bool { return v.ID == id })
}

func (s *Server) mockFromOpenAPI(c *call) (any, error) {
	var b struct {
		Name, Text, URL  string
		Port             int
		CreateCollection *bool
		Validate         *bool
		DelayMs          int
		ErrorRate        float64
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if b.URL != "" {
		var err error
		if b.Text, _, err = convert.Fetch(b.URL); err != nil {
			return nil, err
		}
	}
	doc, _, err := convert.ParseStructured(b.Text)
	if err != nil {
		return nil, err
	}
	if o, isObject := doc.(*ojson.Object); !isObject || o.V("openapi") == nil && o.V("swagger") == nil {
		return nil, model.Errf(400, "This is not an OpenAPI 3 / Swagger 2 document")
	}
	title, routes := hooks.FromOpenAPI(doc)
	if b.Name == "" {
		b.Name = title
	}
	v, err := s.saveMock(c, &hooks.Mock{Name: b.Name, Port: b.Port, Routes: routes, Validate: b.Validate, DelayMs: b.DelayMs, ErrorRate: b.ErrorRate}, "")
	if err != nil {
		return nil, err
	}
	out := ok{"mock": v, "collection": nil}
	if !on(b.CreateCollection) {
		return out, nil
	}
	in, err := convert.Detect(b.Text, "")
	if err != nil || in.Collection == nil {
		return out, err
	}
	base := v.(mockView).BaseURL
	if u, err := url.Parse(convert.NewSpec(doc).BaseURL()); err == nil {
		base += strings.TrimSuffix(u.Path, "/")
	}
	col := in.Collection
	col.Name += " (mock)"
	// not baseUrl: an environment that has one would send the requests somewhere else
	col.Variables = append(slices.DeleteFunc(col.Variables, func(k model.KV) bool { return k.Key == "baseUrl" }), model.Pair("mockUrl", base))
	for _, r := range col.Requests {
		r.URL = strings.Replace(r.URL, "{{baseUrl}}", "{{mockUrl}}", 1)
	}
	if out["collection"], err = s.addCollection(c, col); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Server) addCollection(c *call, col *model.Collection) (any, error) {
	col.FreshIDs()
	if _, err := s.st.PutAll(collectionPuts(col, c.user.Name)); err != nil {
		return nil, err
	}
	s.hub.emit("", "workspace-changed", ok{"what": "all"}) // to this page too
	return ok{"id": col.ID, "name": col.Name, "requests": len(col.Requests)}, nil
}

// mockSMS creates the default mock SMS API with a collection, a suite and a load test that use it.
func (s *Server) mockSMS(c *call) (any, error) {
	b := struct{ Port int }{7100}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	m := hooks.SMS(b.Port)
	v, err := s.saveMock(c, &m, "")
	if err != nil {
		return nil, err
	}
	if err := s.dlrBin(c); err != nil {
		return nil, err
	}
	col := smsCollection(v.(mockView).BaseURL)
	info, err := s.addCollection(c, col)
	if err != nil {
		return nil, err
	}
	cfg := model.DefaultRun()
	cfg.Name, cfg.TPS, cfg.TrackCallbacks = "SMS sending with delivery reports", 20, true
	cfg.Thresholds = []model.Threshold{{Metric: "p95", Op: "<", Value: 500}, {Metric: "errorRate", Op: "<", Value: 1}, {Metric: "cbTimeoutRate", Op: "<", Value: 1}}
	p := &Preset{Name: cfg.Name, Config: cfg, Target: RunTarget{Type: "collection", CollectionID: col.ID, RequestIDs: []string{col.Requests[0].ID}}}
	_ = p.check()
	test := &Suite{Name: "SMS API smoke test", CollectionID: col.ID}
	if err := test.check(); err != nil {
		return nil, err
	}
	if _, err := s.st.PutAll([]store.Put{{Kind: "preset", ID: model.UUID(), Name: p.Name, By: c.user.Name, Body: body(p)}, {Kind: "suite", ID: model.UUID(), Name: test.Name, By: c.user.Name, Body: body(test)}}); err != nil {
		return nil, err
	}
	s.hub.emit("", "suites-changed", ok{})
	s.hub.emit("", "presets-changed", ok{})
	return ok{"mock": v, "collection": info}, nil
}

// dlrBin makes sure that there is a bin for the delivery reports of the mock SMS API.
func (s *Server) dlrBin(c *call) error {
	if s.rcv.hub.Bin("dlr") != nil {
		return nil
	}
	d := hooks.NewBin("dlr")
	d.Name, d.MaxItems = "Delivery reports", 1000
	d.Correlation, d.Status = hooks.Field{From: "json", Path: "$.messageId"}, hooks.Field{From: "json", Path: "$.status"}
	if _, err := s.save(c, "bin", d.ID, d.Name, d, 0); err != nil {
		return err
	}
	s.rcv.hub.SetBin(d)
	s.hub.emit("", "bins-changed", ok{})
	return nil
}

// The address has its own name: an environment with a baseUrl for something else must not redirect these messages.
func smsCollection(base string) *model.Collection {
	yes := model.Bool(true)
	check := func(typ, path, op, value string) model.Assertion {
		return model.Assertion{Type: typ, Path: path, Op: op, Value: model.Text(value), Enabled: yes}
	}
	send := func(name, to, text string, checks ...model.Assertion) *model.Request {
		b := ojson.Of("to", to, "from", "{{sender}}", "text", text, "reference", "{{$uuid}}", "callbackUrl", "{{$callbackUrl(dlr)}}")
		return &model.Request{Name: name, Method: "POST", URL: "{{smsApi}}/v1/messages", Body: model.Body{Mode: "json", Raw: ojson.Pretty(b)}, Assertions: checks}
	}
	first := send("Send a message", "{{recipient}}", "Hello from ApiStorm", check("status", "", "eq", "202"), check("jsonPath", "$.messageId", "exists", ""), check("jsonPath", "$.segments", "eq", "1"))
	first.Extract = []model.Extract{{Var: "messageId", From: "json", Path: "$.messageId", Enabled: yes}}
	status := &model.Request{Name: "Status of the message", URL: "{{smsApi}}/v1/messages/{{messageId}}", Assertions: []model.Assertion{check("status", "", "eq", "200"), check("jsonPath", "$.messageId", "eq", "{{messageId}}")}}
	balance := &model.Request{Name: "Balance", URL: "{{smsApi}}/v1/balance", Assertions: []model.Assertion{check("status", "", "eq", "200"), check("jsonPath", "$.balance", "exists", "")}}
	return (&model.Collection{Name: "SMS API", Description: "Requests for the mock SMS API. Change smsApi to test a real one. Every message asks for a delivery report, which arrives in the bin \"dlr\".",
		Variables: []model.KV{model.Pair("smsApi", base), model.Pair("recipient", "+4915112345678"), model.Pair("sender", "ApiStorm")},
		Requests: []*model.Request{first, status,
			send("Send a long message (3 segments)", "{{recipient}}", strings.TrimSpace(strings.Repeat("This text is longer than one message. ", 9)), check("status", "", "eq", "202"), check("jsonPath", "$.segments", "eq", "3")),
			send("Send Unicode", "{{recipient}}", "नमस्ते 👋", check("status", "", "eq", "202"), check("jsonPath", "$.encoding", "contains", "UCS")),
			send("Reject a wrong number", "12", "Hello", check("status", "", "eq", "400")), balance}}).Normalize()
}
