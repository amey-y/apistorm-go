package smpp

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"maps"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Profile describes a connection: one account at one message centre, with any number of binds.
type Profile struct {
	Name             string `json:"name"`
	Host             string `json:"host"`
	Port             int    `json:"port"`
	SystemID         string `json:"systemId"`
	Password         string `json:"password"`
	SystemType       string `json:"systemType"`
	InterfaceVersion int    `json:"interfaceVersion"`
	AddrTON          int    `json:"addrTon"`
	AddrNPI          int    `json:"addrNpi"`
	AddressRange     string `json:"addressRange"`
	BindType         string `json:"bindType"` // TRX, TX or RX
	Binds            int    `json:"binds"`
	RXBinds          int    `json:"rxBinds"` // additional receivers, usually together with TX
	Window           int    `json:"window"`  // unanswered messages per bind
	MaxTPS           int    `json:"maxTps"`  // of all binds together, 0 = no limit
	EnquireSec       int    `json:"enquireSec"`
	ResponseSec      int    `json:"responseSec"`
	ConnectSec       int    `json:"connectSec"`
	StaggerMs        int    `json:"staggerMs"` // pause between the binds at the start
	Reconnect        *bool  `json:"reconnect"`
	TLS              bool   `json:"tls"`
	TLSVerify        bool   `json:"tlsVerify"`
	Alphabet         string `json:"alphabet"` // meaning of data coding 0 in received messages
	Notes            string `json:"notes"`
	Production       bool   `json:"production"`
}

func DefaultProfile() Profile {
	yes := true
	return Profile{Host: "127.0.0.1", Port: 2775, InterfaceVersion: 0x34, BindType: "TRX", Binds: 1, Window: 50, EnquireSec: 30, ResponseSec: 30, ConnectSec: 10, StaggerMs: 100, Reconnect: &yes, Alphabet: "gsm7"}
}

func (p *Profile) Check() error {
	p.Name, p.Host = strings.TrimSpace(p.Name), strings.TrimSpace(p.Host)
	if p.Host == "" {
		return bad("The connection needs a host")
	}
	if h, port, err := net.SplitHostPort(p.Host); err == nil { // pasted as host:port
		if n, err := strconv.Atoi(port); err == nil {
			p.Host, p.Port = h, n
		}
	}
	if strings.Contains(p.Host, "/") {
		return bad("Enter the host only, without http:// or a path")
	}
	if p.Name == "" {
		p.Name = p.Host
	}
	if p.BindType == "" {
		p.BindType = "TRX"
	}
	if p.BindType != "TRX" && p.BindType != "TX" && p.BindType != "RX" {
		return bad("The bind type must be TRX, TX or RX")
	}
	if p.Alphabet == "" {
		p.Alphabet = "gsm7"
	}
	if p.Alphabet != "gsm7" && p.Alphabet != "gsm7_packed" && p.Alphabet != "latin1" {
		return bad("The default alphabet must be gsm7, gsm7_packed or latin1")
	}
	for _, x := range []struct {
		what   string
		v      int
		lo, hi int
	}{{"The port", p.Port, 1, 65535}, {"The number of binds", p.Binds, 1, 200}, {"The number of additional receivers", p.RXBinds, 0, 200}, {"The window", p.Window, 1, 10000}, {"The TPS limit", p.MaxTPS, 0, 1_000_000},
		{"The interval of enquire_link", p.EnquireSec, 0, 3600}, {"The response timeout", p.ResponseSec, 1, 600}, {"The connection timeout", p.ConnectSec, 1, 120}, {"The pause between binds", p.StaggerMs, 0, 60000},
		{"The interface version", p.InterfaceVersion, 0, 255}, {"TON", p.AddrTON, 0, 255}, {"NPI", p.AddrNPI, 0, 255}} {
		if x.v < x.lo || x.v > x.hi {
			return bad("%s must be between %d and %d", x.what, x.lo, x.hi)
		}
	}
	return nil
}

// Hooks connect a client with the rest of the program. All are optional and must return quickly.
type Hooks struct {
	State   func()                           // a bind changed
	Log     func(level, text string)         // info, warn or error
	Trace   func(bind int, out bool, p *PDU) // every PDU; nil costs nothing
	Answer  func(status uint32, lost bool)   // a message was answered, or never will be
	Inbound func(in *Inbound)                // a delivery report or a message from a phone
	Allow   func(host string) error          // refuses hosts
}

func (h *Hooks) fill() {
	if h.State == nil {
		h.State = func() {}
	}
	if h.Log == nil {
		h.Log = func(string, string) {}
	}
	if h.Answer == nil {
		h.Answer = func(uint32, bool) {}
	}
	if h.Inbound == nil {
		h.Inbound = func(*Inbound) {}
	}
}

type Stats struct {
	Submitted int64            `json:"submitted"`
	Accepted  int64            `json:"accepted"`
	Refused   int64            `json:"refused"`
	Timeouts  int64            `json:"timeouts"`
	Lost      int64            `json:"lost"` // the connection ended before the answer
	Reports   int64            `json:"reports"`
	Unmatched int64            `json:"unmatched"` // reports for unknown messages
	Messages  int64            `json:"messages"`  // from phones
	BytesIn   int64            `json:"bytesIn"`
	BytesOut  int64            `json:"bytesOut"`
	Statuses  map[string]int64 `json:"statuses"` // answers by name
	Receipts  map[string]int64 `json:"receipts"` // reports by state
}

func newStats() Stats { return Stats{Statuses: map[string]int64{}, Receipts: map[string]int64{}} }

type bind struct {
	c     *Client
	index int
	kind  string

	// guarded by c.mu
	state      string // idle, connecting, binding, bound, unbinding, waiting or failed
	err        string
	server     string
	version    string
	since      time.Time
	reconnects int
	rtt        time.Duration
	link       *link
	inflight   int
	submitted  int64
}

// link is one TCP connection of a bind.
type link struct {
	b    *bind
	conn net.Conn
	r    *bufio.Reader

	mu      sync.Mutex
	out     []byte
	spare   []byte
	wake    chan struct{}
	closed  bool
	seq     uint32
	pending map[uint32]*sent

	enquired time.Time // waiting for the answer to enquire_link
	unbound  chan struct{}
}

type sent struct {
	at time.Time
	ch chan Response
}

// Response is the answer to one message.
type Response struct {
	Status    uint32
	MessageID string
	Bind      int
	At        time.Time // when the message was sent
	Took      time.Duration
	In, Out   int
	Err       error // no answer arrived
	Cancelled bool
}

// Client is a connection with its binds. It is safe for concurrent use.
type Client struct {
	p Profile
	h Hooks

	mu      sync.Mutex
	binds   []*bind
	next    int
	waiters []*waiter
	stats   Stats
	cancel  context.CancelFunc
	ending  bool
	wg      sync.WaitGroup
	slot    time.Time // of the next message, with a TPS limit

	rec receipts
	asm assembler
}

type waiter struct {
	ch   chan grant
	gone bool
}

type grant struct {
	b *bind
	l *link
}

func NewClient(p Profile, h Hooks) *Client {
	h.fill()
	c := &Client{p: p, h: h, stats: newStats()}
	c.rec.init()
	for i := range p.Binds {
		c.binds = append(c.binds, &bind{c: c, index: i + 1, kind: p.BindType, state: "idle"})
	}
	for i := range p.RXBinds {
		c.binds = append(c.binds, &bind{c: c, index: p.Binds + i + 1, kind: "RX", state: "idle"})
	}
	return c
}

func (c *Client) Profile() Profile { return c.p }

func (c *Client) set(b *bind, state, err string) {
	c.mu.Lock()
	b.state = state
	if err != "" || state == "bound" {
		b.err = err
	}
	c.mu.Unlock()
	c.h.State()
}

// Start opens all binds in the background and keeps them open.
func (c *Client) Start() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cancel != nil {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	c.cancel = cancel
	for i, b := range c.binds {
		b.state = "connecting"
		c.wg.Go(func() {
			if !sleep(ctx, time.Duration(i*c.p.StaggerMs)*time.Millisecond) {
				c.set(b, "idle", "")
				return
			}
			b.run(ctx)
		})
	}
	c.wg.Go(func() {
		t := time.NewTicker(200 * time.Millisecond)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-t.C:
				c.rec.sweep(now)
				for _, in := range c.asm.sweep(now) {
					c.h.Inbound(in)
				}
			}
		}
	})
}

func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// Close unbinds and ends all connections. Messages in flight get a few seconds for their answers.
func (c *Client) Close() {
	c.mu.Lock()
	cancel := c.cancel
	c.ending = true
	var links []*link
	for _, b := range c.binds {
		if b.link != nil && b.state == "bound" {
			b.state = "unbinding"
			links = append(links, b.link)
		}
	}
	for _, w := range c.waiters {
		w.gone = true
		close(w.ch)
	}
	c.waiters = nil
	c.mu.Unlock()
	if cancel == nil {
		return
	}
	c.h.State()
	var wg sync.WaitGroup
	for _, l := range links {
		wg.Go(func() {
			for end := time.Now().Add(5 * time.Second); l.waiting() > 0 && time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
			}
			l.put(&PDU{Cmd: Unbind}, true)
			select {
			case <-l.unbound:
			case <-time.After(2 * time.Second):
			}
		})
	}
	wg.Wait()
	cancel()
	c.wg.Wait()
	c.mu.Lock()
	for _, b := range c.binds {
		b.state = "idle"
	}
	c.mu.Unlock()
	c.rec.close()
	c.h.State()
}

type BindView struct {
	Index      int     `json:"index"`
	Kind       string  `json:"kind"`
	State      string  `json:"state"`
	Error      string  `json:"error"`
	Server     string  `json:"server"`
	Version    string  `json:"version"`
	UptimeSec  int     `json:"uptimeSec"`
	Reconnects int     `json:"reconnects"`
	RTTMs      float64 `json:"rttMs"`
	InFlight   int     `json:"inFlight"`
	Submitted  int64   `json:"submitted"`
}

// Status is a copy of the state of all binds and the statistics.
func (c *Client) Status() ([]BindView, Stats) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := []BindView{}
	for _, b := range c.binds {
		v := BindView{Index: b.index, Kind: b.kind, State: b.state, Error: b.err, Server: b.server, Version: b.version, Reconnects: b.reconnects, RTTMs: float64(b.rtt.Microseconds()) / 1000, InFlight: b.inflight, Submitted: b.submitted}
		if b.state == "bound" {
			v.UptimeSec = int(time.Since(b.since).Seconds())
		}
		out = append(out, v)
	}
	s := c.stats
	s.Statuses, s.Receipts = maps.Clone(s.Statuses), maps.Clone(s.Receipts)
	return out, s
}

func (c *Client) ResetStats() {
	c.mu.Lock()
	c.stats = newStats()
	for _, b := range c.binds {
		b.submitted, b.reconnects = 0, 0
	}
	c.mu.Unlock()
	c.h.State()
}

// Bound says how many binds can send and how many can receive.
func (c *Client) Bound() (send, receive int) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, b := range c.binds {
		if b.state == "bound" {
			if b.kind != "RX" {
				send++
			}
			if b.kind != "TX" {
				receive++
			}
		}
	}
	return send, receive
}

// WaitBound waits until a bind can send, or for the first final error.
func (c *Client) WaitBound(ctx context.Context) error {
	for {
		c.mu.Lock()
		last, alive, senders := "", false, 0
		for _, b := range c.binds {
			if b.kind == "RX" {
				continue
			}
			senders++
			if b.state == "bound" {
				c.mu.Unlock()
				return nil
			}
			alive = alive || b.state != "failed" && b.state != "idle"
			if b.err != "" {
				last = b.err
			}
		}
		ending := c.ending
		c.mu.Unlock()
		if senders == 0 {
			return bad("This connection has receiver binds only and cannot send")
		}
		if ending || !alive {
			if last == "" {
				last = "the connection is closed"
			}
			return bad("Not connected: %s", last)
		}
		if !sleep(ctx, 20*time.Millisecond) {
			if last == "" {
				last = "no bind within the time"
			}
			return bad("Not connected: %s", last)
		}
	}
}

/* ----------------------------------------------------------------- sending */

// pick reserves a place in the window of the next bind that has one. The caller holds mu.
func (c *Client) pick() (grant, bool) {
	for range c.binds {
		b := c.binds[c.next%len(c.binds)]
		c.next++
		if b.kind != "RX" && b.state == "bound" && b.link != nil && b.inflight < c.p.Window {
			b.inflight++
			return grant{b, b.link}, true
		}
	}
	return grant{}, false
}

// serve gives free places to those who wait. The caller holds mu.
func (c *Client) serve() {
	for len(c.waiters) > 0 {
		if c.waiters[0].gone {
			c.waiters = c.waiters[1:]
			continue
		}
		g, ok := c.pick()
		if !ok {
			return
		}
		c.waiters[0].ch <- g
		c.waiters = c.waiters[1:]
	}
}

func (c *Client) release(g grant) {
	c.mu.Lock()
	if g.b.link == g.l { // else the connection ended and all its places were given back
		g.b.inflight--
	}
	c.serve()
	c.mu.Unlock()
}

var (
	errClosed = errors.New("the connection is closed")
	errNoBind = errors.New("no free place in the window of any bind within the response timeout")
)

func (c *Client) acquire(ctx context.Context) (grant, error) {
	c.mu.Lock()
	if c.ending || c.cancel == nil {
		c.mu.Unlock()
		return grant{}, errClosed
	}
	if len(c.waiters) == 0 {
		if g, ok := c.pick(); ok {
			c.mu.Unlock()
			return g, nil
		}
	}
	w := &waiter{ch: make(chan grant, 1)}
	c.waiters = append(c.waiters, w)
	c.mu.Unlock()
	t := time.NewTimer(time.Duration(c.p.ResponseSec) * time.Second)
	defer t.Stop()
	err := errNoBind
	select {
	case g, open := <-w.ch:
		if !open {
			return g, errClosed
		}
		return g, nil
	case <-ctx.Done():
		err = ctx.Err()
	case <-t.C:
	}
	c.mu.Lock()
	gone := w.gone
	w.gone = true
	c.mu.Unlock()
	select { // it was given in this moment
	case g, open := <-w.ch:
		if open && !gone {
			c.release(g)
		}
	default:
	}
	return grant{}, err
}

// pace keeps the TPS limit of the account.
func (c *Client) pace(ctx context.Context) bool {
	if c.p.MaxTPS <= 0 {
		return true
	}
	c.mu.Lock()
	now := time.Now()
	if c.slot.Before(now) {
		c.slot = now
	}
	at := c.slot
	c.slot = at.Add(time.Second / time.Duration(c.p.MaxTPS))
	c.mu.Unlock()
	return sleep(ctx, time.Until(at))
}

// Submit sends one PDU and waits for the answer.
func (c *Client) Submit(ctx context.Context, m *SM) Response {
	body, err := m.encode()
	if err != nil {
		return Response{Err: err}
	}
	if !c.pace(ctx) {
		return Response{Err: ctx.Err(), Cancelled: true}
	}
	g, err := c.acquire(ctx)
	if err != nil {
		return Response{Err: err, Cancelled: ctx.Err() != nil}
	}
	defer c.release(g)
	s := &sent{ch: make(chan Response, 1)}
	p := &PDU{Cmd: SubmitSM, Body: body}
	if !g.l.request(p, s) {
		return Response{Err: errors.New("the connection was lost")}
	}
	c.mu.Lock()
	c.stats.Submitted++
	g.b.submitted++
	c.mu.Unlock()
	t := time.NewTimer(time.Duration(c.p.ResponseSec) * time.Second)
	defer t.Stop()
	var r Response
	timeout := false
	select {
	case r = <-s.ch:
	case <-t.C:
		timeout = true
	case <-ctx.Done():
		r.Cancelled = true
	}
	if timeout || r.Cancelled {
		g.l.mu.Lock()
		delete(g.l.pending, p.Seq)
		g.l.mu.Unlock()
		select { // it arrived in this moment
		case r = <-s.ch:
			timeout = false
		default:
			r.Err = fmt.Errorf("no answer within %d s", c.p.ResponseSec)
			if r.Cancelled {
				r.Err = ctx.Err()
			}
		}
	}
	r.At, r.Took, r.Bind, r.Out = s.at, time.Since(s.at), g.b.index, p.size()
	c.mu.Lock()
	switch {
	case r.Cancelled:
	case timeout:
		c.stats.Timeouts++
	case r.Err != nil:
		c.stats.Lost++
	case r.Status == 0:
		c.stats.Accepted++
	default:
		c.stats.Refused++
	}
	if r.Err == nil {
		c.stats.Statuses[StatusName(r.Status)]++
	}
	c.mu.Unlock()
	if !r.Cancelled {
		c.h.Answer(r.Status, r.Err != nil)
	}
	return r
}

/* --------------------------------------------------------------- the link */

const maxQueued = 8 << 20

// put queues a PDU for the writer. With number set it gets the next sequence number.
func (l *link) put(p *PDU, number bool) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.queue(p, number)
}

func (l *link) request(p *PDU, s *sent) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	s.at = time.Now()
	if !l.queue(p, true) {
		return false
	}
	l.pending[p.Seq] = s
	return true
}

func (l *link) queue(p *PDU, number bool) bool {
	if l.closed {
		return false
	}
	if number {
		if l.seq++; l.seq > 0x7FFFFFFF {
			l.seq = 1
		}
		p.Seq = l.seq
	}
	if len(l.out) > maxQueued { // the other side does not read
		l.closed = true
		l.conn.Close()
		return false
	}
	l.out = p.append(l.out)
	select {
	case l.wake <- struct{}{}:
	default:
	}
	if t := l.b.c.h.Trace; t != nil {
		t(l.b.index, true, p)
	}
	return true
}

func (l *link) waiting() int { l.mu.Lock(); defer l.mu.Unlock(); return len(l.pending) }

func (l *link) write(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-l.wake:
		}
		l.mu.Lock()
		b := l.out
		l.out, l.spare = l.spare[:0], nil
		l.mu.Unlock()
		_ = l.conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		_, err := l.conn.Write(b)
		l.mu.Lock()
		l.spare = b[:0]
		l.mu.Unlock()
		c := l.b.c
		c.mu.Lock()
		c.stats.BytesOut += int64(len(b))
		c.mu.Unlock()
		if err != nil {
			l.conn.Close()
			return
		}
	}
}

func (l *link) read() (*PDU, error) {
	p, err := readPDU(l.r)
	if err != nil {
		return nil, err
	}
	c := l.b.c
	c.mu.Lock()
	c.stats.BytesIn += int64(p.size())
	c.mu.Unlock()
	if t := c.h.Trace; t != nil {
		t(l.b.index, false, p)
	}
	return p, nil
}

/* --------------------------------------------------------------- the binds */

type refused struct{ status uint32 }

func (e *refused) Error() string { return "the bind was refused: " + StatusText(e.status) }

// final errors do not get better by trying again, and many message centres lock accounts after wrong passwords.
func (e *refused) final() bool { return e.status == StatusPassword || e.status == StatusSystemID }

func explain(err error) string {
	var ne net.Error
	switch {
	case errors.As(err, &ne) && ne.Timeout():
		return "no answer in time"
	case strings.Contains(err.Error(), "connection refused"):
		return "nothing listens on this port"
	case strings.Contains(err.Error(), "no such host"):
		return "the host name is unknown"
	case strings.Contains(err.Error(), "first record does not look like a TLS handshake"):
		return "the port does not use TLS"
	case err.Error() == "EOF" || strings.Contains(err.Error(), "use of closed") || strings.Contains(err.Error(), "reset by peer") || strings.Contains(err.Error(), "unexpected EOF"):
		return "the other side closed the connection"
	}
	return err.Error()
}

func (b *bind) run(ctx context.Context) {
	c := b.c
	delay := time.Second
	for {
		c.set(b, "connecting", "")
		wasBound, err := b.session(ctx)
		if ctx.Err() != nil {
			c.set(b, "idle", "")
			return
		}
		c.mu.Lock()
		ending := c.ending
		c.mu.Unlock()
		if ending {
			c.set(b, "idle", "")
			return
		}
		text := explain(err)
		var r *refused
		again := (c.p.Reconnect == nil || *c.p.Reconnect) && !(errors.As(err, &r) && r.final())
		if wasBound {
			delay = time.Second
			c.h.Log("warn", fmt.Sprintf("bind %d ended: %s", b.index, text))
		} else {
			c.h.Log("error", fmt.Sprintf("bind %d: %s", b.index, text))
		}
		if !again {
			c.set(b, "failed", text)
			return
		}
		c.mu.Lock()
		b.reconnects++
		c.mu.Unlock()
		c.set(b, "waiting", text)
		if !sleep(ctx, delay) {
			c.set(b, "idle", "")
			return
		}
		delay = min(delay*2, 30*time.Second)
	}
}

func (b *bind) session(ctx context.Context) (bound bool, err error) {
	c := b.c
	if c.h.Allow != nil {
		if err := c.h.Allow(c.p.Host); err != nil {
			return false, err
		}
	}
	limit := time.Duration(c.p.ConnectSec) * time.Second
	d := net.Dialer{Timeout: limit, KeepAlive: 30 * time.Second}
	addr := net.JoinHostPort(c.p.Host, strconv.Itoa(c.p.Port))
	var conn net.Conn
	if c.p.TLS {
		conn, err = (&tls.Dialer{NetDialer: &d, Config: &tls.Config{InsecureSkipVerify: !c.p.TLSVerify, ServerName: c.p.Host}}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return false, err
	}
	ctx, cancel := context.WithCancel(ctx)
	l := &link{b: b, conn: conn, r: bufio.NewReaderSize(conn, 64<<10), wake: make(chan struct{}, 1), pending: map[uint32]*sent{}, unbound: make(chan struct{}, 1)}
	stop := context.AfterFunc(ctx, func() { conn.Close() })
	var wg sync.WaitGroup
	wg.Go(func() { l.write(ctx) })
	defer func() {
		cancel()
		stop()
		conn.Close()
		wg.Wait()
		c.mu.Lock()
		if b.link == l {
			b.link, b.inflight = nil, 0
			if b.state == "bound" {
				b.state = "waiting"
			}
		}
		c.mu.Unlock()
		l.mu.Lock()
		l.closed = true
		lost := l.pending
		l.pending = map[uint32]*sent{}
		l.mu.Unlock()
		for _, s := range lost {
			s.ch <- Response{Err: errors.New("the connection was lost before the answer")}
		}
	}()

	c.set(b, "binding", "")
	cmd := map[string]uint32{"TRX": BindTransceiver, "TX": BindTransmitter, "RX": BindReceiver}[b.kind]
	info := bindInfo{c.p.SystemID, c.p.Password, c.p.SystemType, c.p.AddressRange, byte(c.p.InterfaceVersion), byte(c.p.AddrTON), byte(c.p.AddrNPI)}
	l.put(&PDU{Cmd: cmd, Body: info.encode()}, true)
	_ = conn.SetReadDeadline(time.Now().Add(limit))
	for answered := false; !answered; {
		p, err := l.read()
		if err != nil {
			return false, err
		}
		switch p.Cmd {
		case cmd | respBit:
			if p.Status != 0 {
				return false, &refused{p.Status}
			}
			r := &reader{b: p.Body}
			server, version := r.str(), ""
			if v, ok := tlv(r.tlvs(), tagSCVersion); ok && len(v) == 1 {
				version = fmt.Sprintf("%d.%d", v[0]>>4, v[0]&15)
			}
			c.mu.Lock()
			b.server, b.version = server, version
			c.mu.Unlock()
			answered = true
		case GenericNack:
			return false, &refused{p.Status}
		default:
			l.answer(p)
		}
	}
	_ = conn.SetReadDeadline(time.Time{})
	c.mu.Lock()
	b.state, b.err, b.since, b.link, b.inflight = "bound", "", time.Now(), l, 0
	c.serve()
	c.mu.Unlock()
	c.h.Log("info", fmt.Sprintf("bind %d (%s) is open, the message centre calls itself %q", b.index, b.kind, b.server))
	c.h.State()
	wg.Go(func() { l.keepalive(ctx) })
	for {
		p, err := l.read()
		if err != nil {
			l.mu.Lock()
			silent := !l.enquired.IsZero() && time.Since(l.enquired) >= time.Duration(c.p.ResponseSec)*time.Second
			l.mu.Unlock()
			if silent {
				err = errors.New("enquire_link was not answered")
			}
			return true, err
		}
		if err := l.answer(p); err != nil {
			return true, err
		}
	}
}

func (l *link) keepalive(ctx context.Context) {
	p := l.b.c.p
	if p.EnquireSec == 0 {
		return
	}
	every, limit := time.Duration(p.EnquireSec)*time.Second, time.Duration(p.ResponseSec)*time.Second
	for last := time.Now(); sleep(ctx, 200*time.Millisecond); {
		l.mu.Lock()
		waiting := !l.enquired.IsZero()
		silent := waiting && time.Since(l.enquired) >= limit
		due := !waiting && time.Since(last) >= every
		if due {
			last, l.enquired = time.Now(), time.Now()
		}
		l.mu.Unlock()
		if silent {
			l.conn.Close()
			return
		}
		if due {
			l.put(&PDU{Cmd: EnquireLink}, true)
		}
	}
}

// answer handles one PDU of the message centre.
func (l *link) answer(p *PDU) error {
	c := l.b.c
	switch p.Cmd {
	case SubmitSM | respBit, DataSM | respBit, GenericNack:
		l.mu.Lock()
		s := l.pending[p.Seq]
		delete(l.pending, p.Seq)
		l.mu.Unlock()
		if p.Cmd == GenericNack {
			c.h.Log("warn", fmt.Sprintf("bind %d: generic_nack for number %d: %s", l.b.index, p.Seq, StatusText(p.Status)))
		}
		if s == nil {
			return nil // too late
		}
		r := Response{Status: p.Status, In: p.size()}
		if p.Cmd == GenericNack && r.Status == 0 {
			r.Status = 0xFF
		}
		if r.Status == 0 {
			r.MessageID = (&reader{b: p.Body}).str()
		}
		s.ch <- r
	case DeliverSM, DataSM:
		m, err := decodeSM(p.Cmd, p.Body)
		l.put(&PDU{Cmd: p.Cmd | respBit, Seq: p.Seq, Body: []byte{0}}, false)
		if err != nil {
			c.h.Log("warn", fmt.Sprintf("bind %d: a received message cannot be read: %v", l.b.index, err))
			return nil
		}
		c.inbound(l.b.index, m)
	case EnquireLink:
		l.put(&PDU{Cmd: EnquireLink | respBit, Seq: p.Seq}, false)
	case EnquireLink | respBit:
		l.mu.Lock()
		d := time.Since(l.enquired)
		known := !l.enquired.IsZero()
		l.enquired = time.Time{}
		l.mu.Unlock()
		if known {
			c.mu.Lock()
			l.b.rtt = d
			c.mu.Unlock()
		}
	case Unbind:
		l.put(&PDU{Cmd: Unbind | respBit, Seq: p.Seq}, false)
		time.Sleep(50 * time.Millisecond) // for the writer
		return errors.New("the message centre ended the bind (unbind)")
	case Unbind | respBit:
		select {
		case l.unbound <- struct{}{}:
		default:
		}
	case AlertNotification: // must not be answered
	case Outbind:
		c.h.Log("warn", fmt.Sprintf("bind %d: outbind on an open bind was ignored", l.b.index))
	default:
		if p.Cmd&respBit == 0 {
			l.put(&PDU{Cmd: GenericNack, Status: StatusInvalidCmd, Seq: p.Seq}, false)
		}
	}
	return nil
}
