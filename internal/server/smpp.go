package server

import (
	"cmp"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apistorm/internal/files"
	"apistorm/internal/hooks"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/smpp"
	"apistorm/internal/store"
	"apistorm/internal/suite"
	"apistorm/internal/tmpl"
)

// Connection is a stored SMPP account.
type Connection struct {
	ID  string `json:"id"`
	Rev int64  `json:"rev,omitempty"`
	smpp.Profile
	AutoConnect bool `json:"autoConnect"`
}

// Centre is a stored simulated message centre.
type Centre struct {
	ID      string `json:"id"`
	Rev     int64  `json:"rev,omitempty"`
	Name    string `json:"name"`
	Enabled *bool  `json:"enabled"`
	smpp.SMSCConfig
}

// SMSTemplate is a saved message.
type SMSTemplate struct {
	ID     string      `json:"id"`
	Rev    int64       `json:"rev,omitempty"`
	Name   string      `json:"name"`
	Submit smpp.Submit `json:"submit"`
}

func (t *SMSTemplate) check() error {
	if t.Name = strings.TrimSpace(t.Name); t.Name == "" {
		return model.Errf(400, "The message needs a name")
	}
	return t.Submit.Check()
}

/* ---------------------------------------------------------------- activity */

type logLine struct {
	N     int64     `json:"n"`
	At    time.Time `json:"at"`
	Level string    `json:"level"`
	Text  string    `json:"text"`
}

type tracedPDU struct {
	N       int64     `json:"n"`
	At      time.Time `json:"at"`
	Bind    int       `json:"bind"`
	Out     bool      `json:"out"`
	Command string    `json:"command"`
	Status  string    `json:"status"`
	Seq     uint32    `json:"seq"`
	Size    int       `json:"size"`
	pdu     *smpp.PDU
}

type inboundItem struct {
	N int64 `json:"n"`
	smpp.Inbound
}

type sentPart struct {
	Part      int     `json:"part"`
	Status    string  `json:"status"`
	OK        bool    `json:"ok"`
	MessageID string  `json:"messageId"`
	TimeMs    float64 `json:"timeMs"`
	Report    string  `json:"report"` // empty, waiting, missing or the state
	ReportErr string  `json:"reportError,omitempty"`
	ReportMs  float64 `json:"reportMs,omitempty"`
}

type sentItem struct {
	N        int64      `json:"n"` // changes with every update
	ID       string     `json:"id"`
	At       time.Time  `json:"at"`
	By       string     `json:"by"`
	From     string     `json:"from"`
	To       string     `json:"to"`
	Text     string     `json:"text"`
	Encoding string     `json:"encoding"`
	Parts    []sentPart `json:"parts"`
}

type ring[T any] struct {
	l   []T
	max int
}

func (r *ring[T]) add(v T) {
	if r.l = append(r.l, v); len(r.l) >= 2*r.max {
		r.l = append([]T{}, r.l[len(r.l)-r.max:]...)
	}
}

// since returns the newest entries after n, the oldest first.
func since[T any](r *ring[T], n int64, limit int, number func(T) int64) []T {
	out := []T{}
	for _, v := range r.l[max(0, len(r.l)-r.max):] {
		if number(v) > n {
			out = append(out, v)
		}
	}
	return out[max(0, len(out)-limit):]
}

type liveConn struct {
	cfg     Connection
	cl      *smpp.Client // nil while closed
	stale   bool         // the settings changed after the connection was opened
	tracing atomic.Bool

	mu      sync.Mutex
	n       int64
	log     ring[logLine]
	trace   ring[tracedPDU]
	inbound ring[inboundItem]
	sent    ring[*sentItem]
}

func newLiveConn(cfg Connection) *liveConn {
	return &liveConn{cfg: cfg, log: ring[logLine]{max: 500}, trace: ring[tracedPDU]{max: 1000}, inbound: ring[inboundItem]{max: 2000}, sent: ring[*sentItem]{max: 500}}
}

func (c *liveConn) next() int64 { c.n++; return c.n }

func (c *liveConn) logf(level, text string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.log.add(logLine{c.next(), time.Now(), level, text})
}

type liveCentre struct {
	cfg Centre
	srv *smpp.SMSC
	err string

	mu      sync.Mutex
	claimed map[int64]bool // messages that belong to a test already
}

// smppHub holds the open connections and the running message centres.
type smppHub struct {
	s       *Server
	busy    sync.Mutex // one change at a time
	mu      sync.Mutex
	conns   map[string]*liveConn
	centres map[string]*liveCentre
	soon    atomic.Bool
}

// changed tells the page, a few times per second at most.
func (h *smppHub) changed() {
	if h.soon.Swap(true) {
		return
	}
	time.AfterFunc(250*time.Millisecond, func() {
		h.soon.Store(false)
		h.s.hub.emit("", "smpp-changed", ok{})
	})
}

func (h *smppHub) conn(id string) *liveConn {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conns[id]
}

func (h *smppHub) client(id string) (*liveConn, *smpp.Client) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.conns[id]; c != nil {
		return c, c.cl
	}
	return nil, nil
}

func (h *smppHub) centre(id string) (*liveCentre, *smpp.SMSC) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if c := h.centres[id]; c != nil {
		return c, c.srv
	}
	return nil, nil
}

func connectionOf(d *store.Doc) (Connection, error) {
	c := Connection{Profile: smpp.DefaultProfile()}
	err := json.Unmarshal(d.Body, &c)
	c.ID, c.Rev = d.ID, d.Rev
	return c, err
}

func centreOf(d *store.Doc) (Centre, error) {
	c := Centre{SMSCConfig: smpp.DefaultSMSC()}
	err := json.Unmarshal(d.Body, &c)
	c.ID, c.Rev = d.ID, d.Rev
	return c, err
}

func (s *Server) startSMPP() error {
	h := &smppHub{s: s, conns: map[string]*liveConn{}, centres: map[string]*liveCentre{}}
	s.smpp = h
	s.rcv.hub.Forward = h.forward
	return h.load()
}

// load brings centres and connections in line with what is stored, at the start and after an import.
func (h *smppHub) load() error {
	h.busy.Lock()
	defer h.busy.Unlock()
	docs, err := h.s.st.List("smsc", "")
	if err != nil {
		return err
	}
	for _, d := range docs {
		c, err := centreOf(d)
		if err != nil {
			return err
		}
		h.setCentre(c)
	}
	if docs, err = h.s.st.List("smpp", ""); err != nil {
		return err
	}
	for _, d := range docs {
		c, err := connectionOf(d)
		if err != nil {
			return err
		}
		h.mu.Lock()
		known := h.conns[c.ID]
		if known == nil {
			known = newLiveConn(c)
			h.conns[c.ID] = known
		} else {
			known.cfg = c
		}
		open := known.cl != nil
		h.mu.Unlock()
		if c.AutoConnect && !open && c.Check() == nil {
			h.open(known)
		}
	}
	return nil
}

func (h *smppHub) close() {
	h.busy.Lock()
	defer h.busy.Unlock()
	var wg sync.WaitGroup
	h.mu.Lock()
	for _, c := range h.conns {
		if c.cl != nil {
			wg.Go(c.cl.Close)
			c.cl = nil
		}
	}
	h.mu.Unlock()
	wg.Wait()
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, c := range h.centres {
		if c.srv != nil {
			wg.Go(c.srv.Close)
			c.srv = nil
		}
	}
	wg.Wait()
}

/* ------------------------------------------------------------- connections */

// open starts the binds. The caller holds busy.
func (h *smppHub) open(c *liveConn) *smpp.Client {
	id, s := c.cfg.ID, h.s
	cl := smpp.NewClient(c.cfg.Profile, smpp.Hooks{
		State: h.changed,
		Log:   func(level, text string) { c.logf(level, text); h.changed() },
		Trace: func(bind int, out bool, p *smpp.PDU) {
			if !c.tracing.Load() {
				return
			}
			c.mu.Lock()
			defer c.mu.Unlock()
			c.trace.add(tracedPDU{c.next(), time.Now(), bind, out, smpp.CommandName(p.Cmd), smpp.StatusName(p.Status), p.Seq, 16 + len(p.Body), p})
		},
		Answer: func(status uint32, lost bool) { s.traffic.add("smpp:"+id, smpp.Class(status, lost), 1) },
		Inbound: func(in *smpp.Inbound) {
			status := 200
			if in.Kind == "report" && !load.Delivered(in.State) {
				status = 400
			}
			s.traffic.add("smppin:"+id, status, 1)
			c.mu.Lock()
			defer c.mu.Unlock()
			c.inbound.add(inboundItem{c.next(), *in})
		},
	})
	cl.Start()
	h.mu.Lock()
	c.cl, c.stale = cl, false
	h.mu.Unlock()
	return cl
}

func (h *smppHub) shut(c *liveConn) {
	h.mu.Lock()
	cl := c.cl
	c.cl, c.stale = nil, false
	h.mu.Unlock()
	if cl != nil {
		cl.Close()
		c.logf("info", "disconnected")
	}
	h.changed()
}

// ready returns an open client and connects first when needed.
func (h *smppHub) ready(ctx context.Context, id string) (*liveConn, *smpp.Client, error) {
	h.busy.Lock()
	c, cl := h.client(id)
	if c == nil {
		h.busy.Unlock()
		return nil, nil, model.Errf(404, "This SMPP connection was deleted")
	}
	fresh := cl == nil
	if fresh {
		cl = h.open(c)
	}
	h.busy.Unlock()
	ctx, cancel := context.WithTimeout(ctx, time.Duration(c.cfg.ConnectSec+2)*time.Second)
	defer cancel()
	if err := cl.WaitBound(ctx); err != nil {
		if fresh { // do not go on trying what never worked
			h.busy.Lock()
			if _, now := h.client(id); now == cl {
				h.shut(c)
			}
			h.busy.Unlock()
		}
		return nil, nil, err
	}
	return c, cl, nil
}

type connView struct {
	Connection
	Open  bool            `json:"open"`
	Stale bool            `json:"stale"`
	Trace bool            `json:"trace"`
	Links []smpp.BindView `json:"links"` // "binds" is the setting
	Stats *smpp.Stats     `json:"stats"`
	Last  int64           `json:"last"` // number of the newest entry in its activity
}

func (h *smppHub) view(c *liveConn) connView {
	h.mu.Lock()
	v := connView{Connection: c.cfg, Open: c.cl != nil, Stale: c.stale, Trace: c.tracing.Load(), Links: []smpp.BindView{}}
	cl := c.cl
	h.mu.Unlock()
	if v.Password != "" {
		v.Password = masked
	}
	if cl != nil {
		b, st := cl.Status()
		v.Links, v.Stats = b, &st
	}
	c.mu.Lock()
	v.Last = c.n
	c.mu.Unlock()
	return v
}

func (h *smppHub) views() []connView {
	h.mu.Lock()
	l := slices.Collect(maps.Values(h.conns))
	h.mu.Unlock()
	out := []connView{}
	for _, c := range l {
		out = append(out, h.view(c))
	}
	slices.SortFunc(out, func(a, b connView) int { return strings.Compare(a.Name+a.ID, b.Name+b.ID) })
	return out
}

func (h *smppHub) saveConnection(c *call, v Connection, id string) (any, error) {
	if err := v.Check(); err != nil {
		return nil, err
	}
	rev := v.Rev
	if id == "" {
		id, rev = model.UUID(), 0
	}
	v.ID, v.Rev = id, 0
	var err error
	if v.Rev, err = h.s.save(c, "smpp", id, v.Name, v, rev); err != nil {
		return nil, err
	}
	h.mu.Lock()
	x := h.conns[id]
	if x == nil {
		x = newLiveConn(v)
		h.conns[id] = x
	} else {
		old, now := x.cfg.Profile, v.Profile
		old.Name, old.Notes, old.Production = now.Name, now.Notes, now.Production
		x.stale = x.stale || x.cl != nil && !ojson.Equal(ojson.From(old), ojson.From(now))
		x.cfg = v
	}
	h.mu.Unlock()
	h.changed()
	return h.view(x), nil
}

/* ----------------------------------------------------------------- centres */

type centreView struct {
	Centre
	Running bool            `json:"running"`
	Error   string          `json:"error,omitempty"`
	Stats   *smpp.SMSCStats `json:"stats"`
}

// setCentre starts, changes or stops a message centre. The caller holds busy.
func (h *smppHub) setCentre(v Centre) *liveCentre {
	h.mu.Lock()
	c := h.centres[v.ID]
	if c == nil {
		c = &liveCentre{claimed: map[int64]bool{}}
		h.centres[v.ID] = c
	}
	srv, old := c.srv, c.cfg
	c.cfg = v
	h.mu.Unlock()
	if srv != nil && on(v.Enabled) && old.Host == v.Host && old.Port == v.Port && srv.Change(v.SMSCConfig) == nil {
		return c
	}
	if srv != nil {
		srv.Close()
		srv = nil
	}
	problem := ""
	if on(v.Enabled) {
		var err error
		if srv, err = smpp.StartSMSC(v.SMSCConfig); err != nil {
			srv, problem = nil, err.Error()
		} else {
			srv.Answered = func(status uint32) { h.s.traffic.add("smsc:"+v.ID, smpp.Class(status, false), 1) }
			srv.Serve()
		}
	}
	h.mu.Lock()
	c.srv, c.err = srv, problem
	h.mu.Unlock()
	c.mu.Lock()
	clear(c.claimed)
	c.mu.Unlock()
	return c
}

func (h *smppHub) centreViews() []centreView {
	h.mu.Lock()
	out := []centreView{}
	for _, c := range h.centres {
		v := centreView{Centre: c.cfg, Running: c.srv != nil, Error: c.err}
		if v.Password != "" {
			v.Password = masked
		}
		if c.srv != nil {
			st := c.srv.Stats()
			v.Stats = &st
		}
		out = append(out, v)
	}
	h.mu.Unlock()
	slices.SortFunc(out, func(a, b centreView) int { return strings.Compare(a.Name+a.ID, b.Name+b.ID) })
	return out
}

func (h *smppHub) saveCentre(c *call, v Centre, id string) (any, error) {
	if v.Name = strings.TrimSpace(v.Name); v.Name == "" {
		v.Name = "Message centre"
	}
	if v.Host == "" {
		v.Host = "127.0.0.1"
		if !loopback(h.s.cfg.CBHost) { // a shared server
			v.Host = h.s.cfg.CBHost
		}
	}
	if err := v.Check(); err != nil {
		return nil, err
	}
	rev := v.Rev
	if id == "" {
		id, rev = model.UUID(), 0
	}
	v.ID, v.Rev = id, 0
	var err error
	if v.Rev, err = h.s.save(c, "smsc", id, v.Name, v, rev); err != nil {
		return nil, err
	}
	h.setCentre(v)
	h.changed()
	return find(h.centreViews(), func(x centreView) bool { return x.ID == id })
}

// arrivals looks for the messages of a test at one message centre.
func (h *smppHub) arrivals(id string) (func(ctx context.Context, since time.Time, systemID, number, text string) *suite.Arrival, error) {
	c, srv := h.centre(id)
	if c == nil {
		return nil, model.Errf(400, "The message centre of this test was deleted. Edit the test.")
	}
	if srv == nil {
		return nil, model.Errf(409, "The message centre %q is not running", c.cfg.Name)
	}
	return func(ctx context.Context, from time.Time, systemID, number, text string) *suite.Arrival {
		number = smpp.Clean(number)
		var second time.Time // when a message with another text may be taken
		for {
			var best *smpp.Received
			c.mu.Lock()
			for _, m := range srv.Messages(1000) {
				if m.At.Before(from) {
					break
				}
				if c.claimed[m.N] || smpp.Clean(m.To) != number || systemID != "" && m.SystemID != systemID {
					continue
				}
				if best == nil || best.Text != text { // the oldest one with the right text, else the oldest
					best = &m
				} else if m.Text == text {
					best = &m
				}
			}
			if best != nil && best.Text != text && text != "" {
				if second.IsZero() {
					second = time.Now().Add(700 * time.Millisecond)
				}
				if time.Now().Before(second) && ctx.Err() == nil {
					best = nil
				}
			}
			if best != nil {
				if len(c.claimed) > 10_000 {
					clear(c.claimed)
				}
				c.claimed[best.N] = true
			}
			c.mu.Unlock()
			if best != nil {
				return &suite.Arrival{At: best.At, SystemID: best.SystemID, From: best.From, To: best.To, Text: best.Text, Encoding: best.Encoding, Parts: best.Parts, Missing: best.Missing, Status: best.Status, State: best.Report,
					TookMs: float64(best.At.Sub(from).Microseconds()) / 1000}
			}
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(25 * time.Millisecond):
			}
		}
	}, nil
}

/* ----------------------------------------------------------------- sending */

func (s *Server) unconfirmedConnections(l []*liveConn, confirmed []string) []ok {
	var ask []ok
	for _, c := range l {
		if c.cfg.Production && !slices.Contains(confirmed, c.cfg.ID) {
			ask = append(ask, ok{"id": c.cfg.ID, "name": c.cfg.Name})
		}
	}
	return ask
}

// sendMessage sends one message and follows its delivery reports.
func (h *smppHub) sendMessage(ctx context.Context, c *liveConn, cl *smpp.Client, by string, b *smpp.Built, wait time.Duration, settled func(*sentItem)) *sentItem {
	x := &sentItem{ID: model.UUID(), At: time.Now(), By: by, From: b.From, To: b.To, Text: b.Text, Encoding: b.Message.Encoding, Parts: []sentPart{}}
	var open atomic.Int32
	open.Store(1)
	done := func() {
		if open.Add(-1) == 0 && settled != nil {
			c.mu.Lock()
			y := *x
			y.Parts = slices.Clone(x.Parts)
			c.mu.Unlock()
			settled(&y)
		}
	}
	defer done()
	c.mu.Lock()
	x.N = c.next()
	c.sent.add(x)
	c.mu.Unlock()
	update := func(fn func()) {
		c.mu.Lock()
		fn()
		x.N = c.next()
		c.mu.Unlock()
		h.s.hub.emit("", "sms-sent", ok{"connection": c.cfg.ID})
	}
	for i, m := range b.Parts {
		r := cl.Submit(ctx, m)
		p := sentPart{Part: i + 1, Status: smpp.StatusText(r.Status), OK: r.Err == nil && r.Status == 0, MessageID: r.MessageID, TimeMs: float64(r.Took.Microseconds()) / 1000}
		if r.Err != nil {
			p.Status = r.Err.Error()
		}
		if p.OK && m.RegisteredDelivery&3 == 1 && r.MessageID != "" {
			p.Report = "waiting"
		}
		update(func() { x.Parts = append(x.Parts, p) })
		if !p.OK {
			break
		}
		if p.Report == "" {
			continue
		}
		open.Add(1)
		cl.Track(r.MessageID, "", r.At, wait, func(cb load.Callback, d time.Duration) {
			update(func() {
				q := &x.Parts[i]
				q.Report, q.ReportErr, q.ReportMs = cmp.Or(cb.Status, "UNKNOWN"), cb.Error, float64(d.Microseconds())/1000
			})
			done()
		}, func() { update(func() { x.Parts[i].Report = "missing" }); done() })
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	y := *x
	y.Parts = slices.Clone(x.Parts)
	return &y
}

// forward sends a message of a mock API over SMPP and passes on the outcome.
func (h *smppHub) forward(connection, from, to, text string, done func(string)) {
	c, cl := h.client(connection)
	if cl == nil {
		if c != nil {
			c.logf("warn", "a mock wanted to send a message, but the connection is closed")
		}
		done("REJECTD")
		return
	}
	m := smpp.DefaultSubmit()
	m.From, m.To, m.Text = from, to, text
	b, err := m.Build(func(s string) string { return s })
	if err != nil {
		c.logf("warn", "a message of a mock cannot be sent: "+err.Error())
		done("REJECTD")
		return
	}
	go func() {
		h.sendMessage(h.s.life, c, cl, "mock API", b, 2*time.Minute, func(x *sentItem) {
			state := "DELIVRD"
			for _, p := range x.Parts {
				switch {
				case !p.OK:
					state = "REJECTD"
				case p.Report == "missing":
					state = "EXPIRED"
				case p.Report != "DELIVRD":
					state = p.Report
				default:
					continue
				}
				break
			}
			done(state)
		})
	}()
}

/* ------------------------------------------------------------ as load test */

// messageLog writes the story of every message of a run into a file.
type messageLog struct {
	mu  sync.Mutex
	out *files.Output
	w   *csv.Writer
	n   int64
	err error
}

func (s *Server) newMessageLog(name string) (*messageLog, error) {
	out, err := s.files.Create(name+" messages "+time.Now().Format("20060102 150405"), "messages")
	if err != nil {
		return nil, fileErr(err)
	}
	l := &messageLog{out: out, w: csv.NewWriter(out)}
	l.err = l.w.Write([]string{"sent_at", "number", "sender", "part", "parts", "encoding", "status", "message_id", "answer_ms", "report", "report_error", "report_ms", "text"})
	return l, nil
}

func (l *messageLog) add(x smpp.Line) {
	ms := func(d time.Duration) string {
		if d == 0 {
			return ""
		}
		return strconv.FormatFloat(float64(d.Microseconds())/1000, 'f', 1, 64)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.err == nil {
		l.err = l.w.Write([]string{x.At.Format("2006-01-02T15:04:05.000Z07:00"), x.To, x.From, strconv.Itoa(x.Part), strconv.Itoa(x.Parts), x.Encoding, x.Status, x.MessageID, ms(x.Took), x.Report, x.Error, ms(x.ReportTook), x.Text})
		l.n++
	}
}

func (l *messageLog) close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.w.Flush()
	l.out.Close(l.n, errors.Join(l.err, l.w.Error()))
}

func (s *Server) smppOptions(b *startRun, cfg model.RunConfig, set Settings, base load.Options) ([]load.Options, error) {
	var conns []*liveConn
	for _, id := range b.Target.ConnectionIDs {
		c := s.smpp.conn(id)
		if c == nil {
			return nil, model.Errf(400, "An SMPP connection of this test was deleted. Edit the test.")
		}
		conns = append(conns, c)
	}
	if len(conns) == 0 {
		return nil, model.Errf(400, "Choose an SMPP connection")
	}
	m := smpp.DefaultSubmit()
	if b.Target.Message != nil {
		m = *b.Target.Message
	}
	if err := m.Check(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(m.To) == "" {
		return nil, model.Errf(400, "Enter the number, for example {{number}} from the data rows")
	}
	if ask := s.unconfirmedConnections(conns, b.Confirmed); ask != nil {
		return nil, &needsConfirmation{"This sends messages over a production connection. Confirm it first.", ok{"confirm": ask}}
	}
	may := allowed(set.LoadHosts)
	for _, c := range conns {
		if err := may(net.JoinHostPort(c.cfg.Host, strconv.Itoa(c.cfg.Port))); err != nil {
			return nil, model.Errf(400, "%v", err)
		}
	}
	var out []load.Options
	vars := engineVars(base)
	for _, c := range conns {
		_, cl, err := s.smpp.ready(s.life, c.cfg.ID)
		if err != nil {
			return nil, model.Errf(400, "%s: %v", c.cfg.Name, err)
		}
		x := base
		x.Config, x.Target, x.Tracker, x.Collection = cfg, c.cfg.Name, cl, nil
		if x.Config.Name == "" {
			x.Config.Name = "SMPP " + c.cfg.Name
		} else if len(conns) > 1 {
			x.Config.Name += " on " + c.cfg.Name
		}
		x.Config.TrackCallbacks = m.Report&3 == 1 && cfg.TrackCallbacks
		x.Config.TimeoutMs = (c.cfg.ResponseSec*2 + 1) * 1000 // the client has its own limits
		x.Sender = &smpp.Job{Client: cl, Submit: m, Expand: func(n, vu int, data map[string]any) func(string) string {
			row := make(map[string]string, len(data))
			for k, v := range data {
				row[k] = ojson.String(ojson.From(v))
			}
			t := &tmpl.Ctx{Layers: append([]map[string]string{row}, vars...), Iteration: n, VU: vu}
			return t.Expand
		}}
		out = append(out, x)
	}
	return out, nil
}

func engineVars(o load.Options) []map[string]string {
	var out []map[string]string
	if o.Environment != nil {
		out = append(out, model.Vars(o.Environment.Variables))
	}
	return append(out, model.Vars(o.Globals))
}

/* ------------------------------------------------------------------ routes */

func (s *Server) smppRoutes() {
	h := s.smpp
	crud(s, "/api/sms-templates", "smstemplate", func(t *SMSTemplate) (*string, *int64) { return &t.ID, &t.Rev }, func(t *SMSTemplate) string { return t.Name }, (*SMSTemplate).check)
	lock := func(fn func(*call) (any, error)) func(*call) (any, error) {
		return func(c *call) (any, error) {
			h.busy.Lock()
			defer h.busy.Unlock()
			return fn(c)
		}
	}
	s.route("GET /api/smpp", store.Viewer, func(*call) (any, error) {
		return ok{"connections": h.views(), "centres": h.centreViews(), "encodings": smpp.Encodings, "statuses": smpp.Statuses(), "defaults": ok{"connection": Connection{Profile: smpp.DefaultProfile()}, "centre": Centre{SMSCConfig: smpp.DefaultSMSC()}, "message": smpp.DefaultSubmit()}}, nil
	})
	s.route("POST /api/smpp/measure", store.Viewer, func(c *call) (any, error) {
		var b struct {
			Text, Encoding, Long string
			DataCoding           *int
		}
		if err := c.read(&b); err != nil {
			return nil, err
		}
		m, err := smpp.Encode(b.Text, b.Encoding, b.Long, b.DataCoding)
		if err != nil {
			return nil, err
		}
		texts := []string{}
		for _, p := range m.Parts {
			texts = append(texts, p.Text)
		}
		n := len(m.Parts)
		if b.Text == "" {
			n = 0
		}
		return ok{"message": m, "parts": n, "texts": texts}, nil
	})

	/* connections */
	s.route("POST /api/smpp/connections", store.Editor, lock(func(c *call) (any, error) {
		v := Connection{Profile: smpp.DefaultProfile()}
		if err := c.read(&v); err != nil {
			return nil, err
		}
		if v.Password == masked { // a copy of another one, whose password the page does not know
			v.Password = ""
			if from := h.conn(c.query("copyOf")); from != nil {
				v.Password = from.cfg.Password
			}
		}
		return h.saveConnection(c, v, "")
	}))
	s.route("PUT /api/smpp/connections/{id}", store.Editor, lock(func(c *call) (any, error) {
		cur := h.conn(c.id())
		if cur == nil {
			return nil, store.ErrNotFound
		}
		v := cur.cfg
		v.Rev = 0
		if err := c.read(&v); err != nil {
			return nil, err
		}
		if v.Password == masked {
			v.Password = cur.cfg.Password
		}
		return h.saveConnection(c, v, c.id())
	}))
	s.route("DELETE /api/smpp/connections/{id}", store.Editor, lock(func(c *call) (any, error) {
		cur := h.conn(c.id())
		if cur == nil {
			return nil, store.ErrNotFound
		}
		if err := s.drop(c, "smpp"); err != nil {
			return nil, err
		}
		h.shut(cur)
		h.mu.Lock()
		delete(h.conns, c.id())
		h.mu.Unlock()
		s.traffic.forget("smpp:" + c.id())
		s.traffic.forget("smppin:" + c.id())
		return nil, nil
	}))
	one := func(fn func(c *call, x *liveConn) (any, error)) func(*call) (any, error) {
		return func(c *call) (any, error) {
			x := h.conn(c.id())
			if x == nil {
				return nil, store.ErrNotFound
			}
			return fn(c, x)
		}
	}
	s.route("POST /api/smpp/connections/{id}/connect", store.Editor, lock(one(func(c *call, x *liveConn) (any, error) {
		if x.cl != nil && !x.stale {
			b, _ := x.cl.Status()
			if !slices.ContainsFunc(b, func(b smpp.BindView) bool { return b.State == "failed" }) {
				return h.view(x), nil
			}
		}
		h.shut(x)
		h.open(x)
		return h.view(x), nil
	})))
	s.route("POST /api/smpp/connections/{id}/disconnect", store.Editor, lock(one(func(_ *call, x *liveConn) (any, error) { h.shut(x); return h.view(x), nil })))
	s.route("POST /api/smpp/connections/{id}/reset", store.Editor, one(func(c *call, x *liveConn) (any, error) {
		if _, cl := h.client(c.id()); cl != nil {
			cl.ResetStats()
		}
		s.traffic.reset("smpp:" + c.id())
		s.traffic.reset("smppin:" + c.id())
		s.hub.emit("", "traffic-reset", ok{"source": "smpp:" + c.id()})
		h.changed()
		return nil, nil
	}))
	s.route("POST /api/smpp/connections/{id}/trace", store.Editor, one(func(c *call, x *liveConn) (any, error) {
		var b struct{ On bool }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		x.tracing.Store(b.On)
		h.changed()
		return nil, nil
	}))
	s.route("POST /api/smpp/connections/{id}/clear", store.Editor, one(func(c *call, x *liveConn) (any, error) {
		x.mu.Lock()
		x.log.l, x.trace.l, x.inbound.l, x.sent.l = nil, nil, nil, nil
		x.mu.Unlock()
		s.hub.emit("", "smpp-cleared", ok{"connection": c.id()})
		return nil, nil
	}))
	s.route("GET /api/smpp/connections/{id}/activity", store.Viewer, one(func(c *call, x *liveConn) (any, error) {
		after, _ := strconv.ParseInt(c.query("after"), 10, 64)
		x.mu.Lock()
		defer x.mu.Unlock()
		sent := since(&x.sent, after, 500, func(v *sentItem) int64 { return v.N })
		copies := make([]sentItem, len(sent)) // the originals change while they are written
		for i, v := range sent {
			copies[i] = *v
			copies[i].Parts = slices.Clone(v.Parts)
		}
		return ok{"last": x.n, "log": since(&x.log, after, 300, func(v logLine) int64 { return v.N }), "trace": since(&x.trace, after, 300, func(v tracedPDU) int64 { return v.N }),
			"inbound": since(&x.inbound, after, 500, func(v inboundItem) int64 { return v.N }), "sent": copies}, nil
	}))
	s.route("GET /api/smpp/connections/{id}/pdu/{n}", store.Viewer, one(func(c *call, x *liveConn) (any, error) {
		n, _ := strconv.ParseInt(c.r.PathValue("n"), 10, 64)
		x.mu.Lock()
		defer x.mu.Unlock()
		for _, v := range x.trace.l {
			if v.N == n {
				p := v.pdu
				raw := ""
				if !strings.HasPrefix(v.Command, "bind_") || strings.HasSuffix(v.Command, "_resp") { // these contain the password
					raw = fmt.Sprintf("% x", p.Bytes())
				}
				return ok{"pdu": v, "fields": smpp.Describe(p), "hex": raw}, nil
			}
		}
		return nil, store.ErrNotFound
	}))
	s.route("GET /api/smpp/connections/{id}/inbound.csv", store.Viewer, one(func(c *call, x *liveConn) (any, error) {
		x.mu.Lock()
		l := since(&x.inbound, 0, 1<<20, func(v inboundItem) int64 { return v.N })
		x.mu.Unlock()
		var sb strings.Builder
		w := csv.NewWriter(&sb)
		_ = w.Write([]string{"at", "kind", "from", "to", "message_id", "state", "error", "matched", "report_ms", "text"})
		for _, v := range l {
			_ = w.Write([]string{v.At.Format(time.RFC3339Nano), v.Kind, v.From, v.To, v.MessageID, v.State, v.Error, strconv.FormatBool(v.Matched), strconv.FormatFloat(v.LatencyMs, 'f', -1, 64), v.Text})
		}
		w.Flush()
		c.download("received-"+x.cfg.Name+".csv", "text/csv", sb.String())
		return nil, nil
	}))
	s.route("POST /api/smpp/connections/{id}/send", store.Editor, one(func(c *call, x *liveConn) (any, error) {
		var b struct {
			Message       smpp.Submit
			EnvironmentID string
			Confirmed     []string
		}
		if err := c.read(&b); err != nil {
			return nil, err
		}
		if err := b.Message.Check(); err != nil {
			return nil, err
		}
		if ask := s.unconfirmedConnections([]*liveConn{x}, b.Confirmed); ask != nil {
			return nil, &needsConfirmation{"This sends a real message over a production connection. Confirm it first.", ok{"confirm": ask}}
		}
		t := &target{EnvironmentID: b.EnvironmentID}
		if err := s.surroundings(t); err != nil {
			return nil, err
		}
		m, err := b.Message.Build(s.ctx(t).Expand)
		if err != nil {
			return nil, err
		}
		if m.To == "" || strings.Contains(m.To, "{{") {
			return nil, model.Errf(400, "Enter the number of the recipient")
		}
		_, cl, err := h.ready(c.r.Context(), c.id())
		if err != nil {
			return nil, err
		}
		return h.sendMessage(c.r.Context(), x, cl, c.user.Name, m, time.Duration(t.set.CallbackWaitMs)*time.Millisecond, nil), nil
	}))

	/* message centres */
	s.route("POST /api/smpp/centres", store.Editor, lock(func(c *call) (any, error) {
		v := Centre{SMSCConfig: smpp.DefaultSMSC()}
		v.Outcomes = nil // a list in the request must replace the default, not merge with it
		if err := c.read(&v); err != nil {
			return nil, err
		}
		if v.Outcomes == nil {
			v.Outcomes = smpp.DefaultSMSC().Outcomes
		}
		return h.saveCentre(c, v, "")
	}))
	change := func(fn func(*Centre)) func(*call) (any, error) {
		return lock(func(c *call) (any, error) {
			cur, _ := h.centre(c.id())
			if cur == nil {
				return nil, store.ErrNotFound
			}
			v := cur.cfg
			v.Rev, v.Outcomes, v.Rules = 0, nil, nil
			if err := c.read(&v); err != nil {
				return nil, err
			}
			if v.Password == masked {
				v.Password = cur.cfg.Password
			}
			if v.Outcomes == nil {
				v.Outcomes = slices.Clone(cur.cfg.Outcomes)
			}
			if v.Rules == nil {
				v.Rules = slices.Clone(cur.cfg.Rules)
			}
			if fn != nil {
				fn(&v)
			}
			return h.saveCentre(c, v, c.id())
		})
	}
	s.route("PUT /api/smpp/centres/{id}", store.Editor, change(nil))
	s.route("POST /api/smpp/centres/{id}/start", store.Editor, change(func(v *Centre) { v.Enabled = model.Bool(true) }))
	s.route("POST /api/smpp/centres/{id}/stop", store.Editor, change(func(v *Centre) { v.Enabled = model.Bool(false) }))
	s.route("DELETE /api/smpp/centres/{id}", store.Editor, lock(func(c *call) (any, error) {
		cur, srv := h.centre(c.id())
		if cur == nil {
			return nil, store.ErrNotFound
		}
		if err := s.drop(c, "smsc"); err != nil {
			return nil, err
		}
		if srv != nil {
			srv.Close()
		}
		h.mu.Lock()
		delete(h.centres, c.id())
		h.mu.Unlock()
		s.traffic.forget("smsc:" + c.id())
		h.changed()
		return nil, nil
	}))
	running := func(fn func(c *call, srv *smpp.SMSC) (any, error)) func(*call) (any, error) {
		return func(c *call) (any, error) {
			cur, srv := h.centre(c.id())
			if cur == nil {
				return nil, store.ErrNotFound
			}
			if srv == nil {
				return nil, model.Errf(409, "This message centre is not running")
			}
			return fn(c, srv)
		}
	}
	s.route("GET /api/smpp/centres/{id}/messages", store.Viewer, func(c *call) (any, error) {
		cur, srv := h.centre(c.id())
		if cur == nil {
			return nil, store.ErrNotFound
		}
		if srv == nil {
			return []any{}, nil
		}
		return srv.Messages(500), nil
	})
	s.route("POST /api/smpp/centres/{id}/reset", store.Editor, running(func(c *call, srv *smpp.SMSC) (any, error) {
		srv.Reset()
		s.traffic.reset("smsc:" + c.id())
		s.hub.emit("", "traffic-reset", ok{"source": "smsc:" + c.id()})
		h.changed()
		return nil, nil
	}))
	s.route("POST /api/smpp/centres/{id}/incoming", store.Editor, running(func(c *call, srv *smpp.SMSC) (any, error) {
		var b struct{ SystemID, From, To, Text string }
		if err := c.read(&b); err != nil {
			return nil, err
		}
		if b.From == "" || b.Text == "" {
			return nil, model.Errf(400, "Enter the number of the phone and a text")
		}
		return nil, srv.Incoming(b.SystemID, b.From, b.To, b.Text)
	}))
	s.route("POST /api/smpp/demo", store.Editor, s.smppDemo)
}

// smppDemo sets up a simulated message centre with a connection, or the whole way from an API over SMPP to the callback.
func (s *Server) smppDemo(c *call) (any, error) {
	b := struct {
		Port, APIPort int
		API           bool
	}{Port: 2775, APIPort: 7100}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	h := s.smpp
	h.busy.Lock()
	centre := Centre{Name: "Simulated message centre", SMSCConfig: smpp.DefaultSMSC()}
	centre.Port = b.Port
	// long enough that random numbers of a load test do not end like this
	centre.Rules = []smpp.Rule{{Number: "*000000", Status: smpp.StatusSubmitFail}, {Number: "*111111", State: "UNDELIV", Error: "001"}, {Number: "*222222", State: "EXPIRED", Error: "002"}, {Number: "*333333", State: "NONE"}}
	centre.Outcomes = []smpp.Outcome{{Value: "DELIVRD", Weight: 1, Error: "000"}}
	cv, err := h.saveCentre(c, centre, "")
	if err != nil {
		h.busy.Unlock()
		return nil, err
	}
	v := cv.(centreView)
	conn := Connection{Profile: smpp.DefaultProfile(), AutoConnect: true}
	conn.Name, conn.Port, conn.SystemID, conn.Password = "Demo connection", b.Port, "apistorm", "secret"
	if centre.Host = v.Host; !loopback(v.Host) && v.Host != "0.0.0.0" {
		conn.Host = v.Host
	}
	xv, err := h.saveConnection(c, conn, "")
	if err != nil {
		h.busy.Unlock()
		return nil, err
	}
	x := xv.(connView)
	h.open(h.conn(x.ID))
	h.busy.Unlock()
	out := ok{"centre": v, "connection": x}
	if !b.API {
		return out, nil
	}
	s.rcv.busy.Lock()
	defer s.rcv.busy.Unlock()
	m := hooks.SMS(b.APIPort)
	m.Name = "Mock SMS API over SMPP"
	for i := range m.Routes {
		if r := m.Routes[i].Callback; r != nil {
			r.Via = x.ID
		}
	}
	mv, err := s.saveMock(c, &m, "")
	if err != nil {
		return nil, err
	}
	if err := s.dlrBin(c); err != nil {
		return nil, err
	}
	col := smsCollection(mv.(mockView).BaseURL)
	col.Name = "SMS API over SMPP"
	info, err := s.addCollection(c, col)
	if err != nil {
		return nil, err
	}
	d := suite.DefaultDelivery()
	d.Report, d.CentreID, d.TimeoutMs = true, v.ID, 15_000
	test := &Suite{Name: "Message delivery, end to end", CollectionID: col.ID, Requests: []string{col.Requests[0].ID, col.Requests[2].ID, col.Requests[3].ID}, Delivery: d}
	if err := test.check(); err != nil {
		return nil, err
	}
	id := model.UUID()
	if _, err := s.st.Put(store.Put{Kind: "suite", ID: id, Name: test.Name, By: c.user.Name, Body: body(test)}); err != nil {
		return nil, err
	}
	s.hub.emit("", "suites-changed", ok{})
	out["mock"], out["collection"], out["suiteId"] = mv, info, id
	return out, nil
}
