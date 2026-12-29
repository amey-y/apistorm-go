package smpp

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"net"
	"path"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apistorm/internal/model"
)

type Outcome struct {
	Value  string  `json:"value"`
	Weight float64 `json:"weight"`
	Error  string  `json:"error"`
}

// Rule treats some numbers differently, for example "*000" always fails.
type Rule struct {
	Number string `json:"number"` // * stands for any digits
	Status uint32 `json:"status"` // answer to submit_sm, 0 accepts the message
	State  string `json:"state"`  // of the delivery report; empty follows the outcomes, "none" sends no report
	Error  string `json:"error"`
}

// SMSCConfig describes a simulated message centre.
type SMSCConfig struct {
	Host        string    `json:"host"`
	Port        int       `json:"port"`
	SystemID    string    `json:"systemId"` // empty accepts everybody
	Password    string    `json:"password"`
	MaxBinds    int       `json:"maxBinds"` // per system id, 0 = no limit
	MaxTPS      int       `json:"maxTps"`   // per bind, 0 = no limit
	RejectPct   float64   `json:"rejectPct"`
	RejectCode  uint32    `json:"rejectCode"`
	AnswerMs    int       `json:"answerMs"`
	AnswerJitMs int       `json:"answerJitterMs"`
	Reports     *bool     `json:"reports"`
	ReportMs    int       `json:"reportMs"`
	ReportJitMs int       `json:"reportJitterMs"`
	Outcomes    []Outcome `json:"outcomes"`
	Rules       []Rule    `json:"rules"`
	IDs         string    `json:"ids"` // hex, decimal, uuid, or mixed: hexadecimal in the answer and decimal in the report
	Alphabet    string    `json:"alphabet"`
}

func DefaultSMSC() SMSCConfig {
	yes := true
	return SMSCConfig{Port: 2775, MaxBinds: 10, RejectCode: StatusSubmitFail, Reports: &yes, ReportMs: 1000, ReportJitMs: 500, IDs: "hex", Alphabet: "gsm7", Rules: []Rule{},
		Outcomes: []Outcome{{Value: "DELIVRD", Weight: 95, Error: "000"}, {Value: "UNDELIV", Weight: 5, Error: "001"}}}
}

func (c *SMSCConfig) Check() error {
	if c.Port < 1 || c.Port > 65535 {
		return bad("The port must be between 1 and 65535")
	}
	if c.RejectPct < 0 || c.RejectPct > 100 {
		return bad("The share of refused messages must be between 0 and 100 %%")
	}
	for _, n := range []*int{&c.MaxBinds, &c.MaxTPS, &c.AnswerMs, &c.AnswerJitMs, &c.ReportMs, &c.ReportJitMs} {
		*n = min(max(*n, 0), 86_400_000)
	}
	if c.RejectCode == 0 {
		c.RejectCode = StatusSubmitFail
	}
	if c.IDs == "" {
		c.IDs = "hex"
	}
	if c.IDs != "hex" && c.IDs != "decimal" && c.IDs != "uuid" && c.IDs != "mixed" {
		return bad("Message ids can be hex, decimal, uuid or mixed")
	}
	if c.Outcomes == nil {
		c.Outcomes = []Outcome{}
	}
	if c.Rules == nil {
		c.Rules = []Rule{}
	}
	for i := range c.Outcomes {
		o := &c.Outcomes[i]
		if o.Value = strings.ToUpper(strings.TrimSpace(o.Value)); o.Value == "" || o.Weight < 0 {
			return bad("Every outcome needs a state and a weight that is not negative")
		}
	}
	for i := range c.Rules {
		r := &c.Rules[i]
		if r.Number = strings.TrimSpace(r.Number); r.Number == "" {
			return bad("Every rule needs a number; * stands for any digits")
		}
		if _, err := path.Match(r.Number, "1"); err != nil {
			return bad("The number %q of a rule is not valid; * stands for any digits", r.Number)
		}
		r.State = strings.ToUpper(strings.TrimSpace(r.State))
	}
	return nil
}

// Received is a complete message that arrived at the simulated message centre.
type Received struct {
	N          int64     `json:"n"`
	At         time.Time `json:"at"`
	SystemID   string    `json:"systemId"`
	From       string    `json:"from"`
	To         string    `json:"to"`
	Text       string    `json:"text"`
	Encoding   string    `json:"encoding"`
	DataCoding byte      `json:"dataCoding"`
	Parts      int       `json:"parts"`
	Missing    int       `json:"missing,omitempty"`
	IDs        []string  `json:"ids"`
	Status     string    `json:"status"`           // answer to the message
	Report     string    `json:"report,omitempty"` // state of the delivery report
	refused    bool
}

type SMSCStats struct {
	Binds       int              `json:"binds"`
	Bound       map[string]int   `json:"bound"`
	Parts       int64            `json:"parts"` // received submit_sm
	Messages    int64            `json:"messages"`
	Accepted    int64            `json:"accepted"`
	Refused     int64            `json:"refused"`
	Throttled   int64            `json:"throttled"`
	Reports     int64            `json:"reports"`
	Undelivered int64            `json:"unsentReports"` // reports without a receiver
	BindErrors  int64            `json:"bindErrors"`
	States      map[string]int64 `json:"states"`
}

const keptMessages = 1000

// SMSC is a running simulated message centre.
type SMSC struct {
	Answered func(status uint32) // for statistics
	Message  func(Received)      // a complete message arrived

	cfg  atomic.Pointer[SMSCConfig]
	ln   net.Listener
	ctx  context.Context
	stop context.CancelFunc
	wg   sync.WaitGroup
	ids  atomic.Uint64

	mu    sync.Mutex
	conns map[*session]bool
	stats SMSCStats
	n     int64
	last  []Received
	parts map[string]*gathering
}

type gathering struct {
	r     Received
	texts map[byte]string
	total byte
	ids   map[byte]string
	last  time.Time
}

type session struct {
	s      *SMSC
	id     string // of the system
	cmd    uint32
	link   *link
	recent []time.Time // of the last messages, for the TPS limit
}

func StartSMSC(cfg SMSCConfig) (*SMSC, error) {
	if err := cfg.Check(); err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port)))
	if err != nil {
		if strings.Contains(err.Error(), "in use") {
			return nil, model.Errf(409, "Port %d is already in use", cfg.Port)
		}
		return nil, err
	}
	s := &SMSC{Answered: func(uint32) {}, Message: func(Received) {}, ln: ln, conns: map[*session]bool{}, parts: map[string]*gathering{}}
	s.cfg.Store(&cfg)
	s.stats.States = map[string]int64{}
	s.ids.Store(uint64(time.Now().UnixMilli()) << 16)
	s.ctx, s.stop = context.WithCancel(context.Background())
	return s, nil
}

// Serve accepts connections in the background. Set the functions before.
func (s *SMSC) Serve() {
	s.wg.Go(func() {
		for {
			c, err := s.ln.Accept()
			if err != nil {
				if s.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
					return
				}
				sleep(s.ctx, 50*time.Millisecond)
				continue
			}
			s.wg.Go(func() { s.serve(c) })
		}
	})
	s.wg.Go(func() {
		for sleep(s.ctx, 10*time.Second) {
			s.sweep(time.Now())
		}
	})
}

// Change takes new settings without closing the binds. Host and port stay.
func (s *SMSC) Change(cfg SMSCConfig) error {
	if err := cfg.Check(); err != nil {
		return err
	}
	s.cfg.Store(&cfg)
	return nil
}

func (s *SMSC) Close() {
	s.stop()
	s.ln.Close()
	s.mu.Lock()
	for c := range s.conns {
		c.link.conn.Close()
	}
	s.mu.Unlock()
	s.wg.Wait()
}

func (s *SMSC) Stats() SMSCStats {
	s.mu.Lock()
	defer s.mu.Unlock()
	x := s.stats
	x.States, x.Bound, x.Binds = maps.Clone(x.States), map[string]int{}, 0
	for c := range s.conns {
		if c.cmd != 0 {
			x.Bound[c.id]++
			x.Binds++
		}
	}
	return x
}

// Reset clears statistics and messages.
func (s *SMSC) Reset() {
	s.mu.Lock()
	s.stats, s.last = SMSCStats{States: map[string]int64{}}, nil
	s.mu.Unlock()
}

// Messages returns the newest messages first.
func (s *SMSC) Messages(limit int) []Received {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []Received{}
	for i := len(s.last) - 1; i >= 0 && len(out) < limit; i-- {
		out = append(out, s.last[i])
	}
	return out
}

func (s *SMSC) serve(conn net.Conn) {
	ctx, cancel := context.WithCancel(s.ctx)
	// The link of the client also does the work here; its client only counts bytes.
	l := &link{b: &bind{c: &Client{stats: newStats()}}, conn: conn, r: bufio.NewReaderSize(conn, 64<<10), wake: make(chan struct{}, 1), pending: map[uint32]*sent{}}
	x := &session{s: s, link: l}
	s.mu.Lock()
	s.conns[x] = true
	s.mu.Unlock()
	var wg sync.WaitGroup
	wg.Go(func() { l.write(ctx) })
	defer func() {
		s.mu.Lock()
		delete(s.conns, x)
		s.mu.Unlock()
		l.mu.Lock()
		l.closed = true
		l.mu.Unlock()
		cancel()
		conn.Close()
		wg.Wait()
	}()
	_ = conn.SetReadDeadline(time.Now().Add(time.Minute)) // to bind
	for {
		p, err := readPDU(l.r)
		if err != nil {
			return
		}
		switch p.Cmd {
		case BindTransceiver, BindTransmitter, BindReceiver:
			status := x.bind(p)
			body := cstr(nil, "ApiStorm", 0)
			if status != 0 {
				body = nil
			} else {
				body = appendTLVs(body, []TLV{{tagSCVersion, []byte{0x34}}})
				_ = conn.SetReadDeadline(time.Time{})
			}
			l.put(&PDU{Cmd: p.Cmd | respBit, Status: status, Seq: p.Seq, Body: body}, false)
		case SubmitSM:
			x.submit(p)
		case EnquireLink:
			l.put(&PDU{Cmd: EnquireLink | respBit, Seq: p.Seq}, false)
		case Unbind:
			l.put(&PDU{Cmd: Unbind | respBit, Seq: p.Seq}, false)
			time.Sleep(30 * time.Millisecond) // for the writer
			return
		default:
			if p.Cmd&respBit == 0 {
				l.put(&PDU{Cmd: GenericNack, Status: StatusInvalidCmd, Seq: p.Seq}, false)
			}
		}
	}
}

func (x *session) bind(p *PDU) uint32 {
	b, s, cfg := decodeBind(p.Body), x.s, x.s.cfg.Load()
	s.mu.Lock()
	defer s.mu.Unlock()
	status := uint32(0)
	n := 0
	for c := range s.conns {
		n += b2i(c.cmd != 0 && c.id == b.systemID)
	}
	switch {
	case x.cmd != 0:
		return StatusAlreadyBound
	case cfg.SystemID != "" && b.systemID != cfg.SystemID:
		status = StatusSystemID
	case cfg.Password != "" && b.password != cfg.Password:
		status = StatusPassword
	case cfg.MaxBinds > 0 && n >= cfg.MaxBinds:
		status = StatusBindFailed
	}
	if status != 0 {
		s.stats.BindErrors++
		return status
	}
	x.id, x.cmd = b.systemID, p.Cmd
	return 0
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

func spread(ms, jitter int) time.Duration {
	d := time.Duration(ms) * time.Millisecond
	if jitter > 0 {
		d += time.Duration(rand.Float64() * float64(jitter) * float64(time.Millisecond))
	}
	return max(d, 0)
}

func (c *SMSCConfig) newID(n uint64) (answer, report string) {
	switch c.IDs {
	case "decimal":
		answer = strconv.FormatUint(n, 10)
	case "uuid":
		answer = model.UUID()
	case "mixed":
		return strconv.FormatUint(n, 16), strconv.FormatUint(n, 10)
	default:
		answer = strconv.FormatUint(n, 16)
	}
	return answer, answer
}

func (c *SMSCConfig) outcome() (string, string) {
	total := 0.0
	for _, o := range c.Outcomes {
		total += o.Weight
	}
	at := rand.Float64() * total
	for _, o := range c.Outcomes {
		if at -= o.Weight; at < 0 {
			return o.Value, o.Error
		}
	}
	return "DELIVRD", "000"
}

func (x *session) submit(p *PDU) {
	s, cfg := x.s, x.s.cfg.Load()
	now := time.Now()
	status := uint32(0)
	var rule *Rule
	m, err := decodeSM(SubmitSM, p.Body)
	switch {
	case x.cmd == 0 || x.cmd == BindReceiver:
		status = StatusNotBound
	case err != nil:
		status = 0x02
	default:
		for i := range cfg.Rules {
			if fits, _ := path.Match(cfg.Rules[i].Number, strings.TrimPrefix(m.Dest, "+")); fits {
				rule = &cfg.Rules[i]
				status = rule.Status
				break
			}
		}
		if status == 0 && cfg.MaxTPS > 0 {
			for len(x.recent) > 0 && now.Sub(x.recent[0]) >= time.Second {
				x.recent = x.recent[1:]
			}
			if len(x.recent) >= cfg.MaxTPS {
				status = StatusThrottled
			} else {
				x.recent = append(x.recent, now)
			}
		}
		if status == 0 && rule == nil && cfg.RejectPct > 0 && rand.Float64()*100 < cfg.RejectPct {
			status = cfg.RejectCode
		}
	}
	answer := &PDU{Cmd: SubmitSM | respBit, Status: status, Seq: p.Seq}
	id, reportID := "", ""
	if status == 0 {
		id, reportID = cfg.newID(s.ids.Add(1))
		answer.Body = cstr(nil, id, 0)
	}
	state, code := "", ""
	if status == 0 && (cfg.Reports == nil || *cfg.Reports) && m.RegisteredDelivery&3 != 0 {
		state, code = cfg.outcome()
		if rule != nil && rule.State != "" {
			state, code = rule.State, rule.Error
		}
		if state == "NONE" || m.RegisteredDelivery&3 == 2 && state == "DELIVRD" { // 2 asks for failures only
			state = ""
		}
	}
	s.mu.Lock()
	s.stats.Parts++
	switch {
	case status == 0:
		s.stats.Accepted++
	case status == StatusThrottled:
		s.stats.Throttled++
	default:
		s.stats.Refused++
	}
	s.mu.Unlock()
	s.Answered(status)
	if status == StatusThrottled || err != nil || x.cmd == 0 || x.cmd == BindReceiver {
		x.link.put(answer, false)
		return
	}
	s.keep(x.id, m, id, status, state, cfg)
	delay := spread(cfg.AnswerMs, cfg.AnswerJitMs)
	if delay == 0 {
		x.link.put(answer, false)
	} else {
		time.AfterFunc(delay, func() { x.link.put(answer, false) })
	}
	if state == "" {
		return
	}
	if code == "" {
		code = "000"
	}
	send := func() { s.report(x, m, reportID, state, code, now) }
	if delay += spread(cfg.ReportMs, cfg.ReportJitMs); delay == 0 {
		send()
	} else {
		time.AfterFunc(delay, send)
	}
}

var stateCodes = func() map[string]byte {
	m := map[string]byte{}
	for k, v := range states {
		m[v] = k
	}
	return m
}()

func (s *SMSC) report(x *session, m *SM, id, state, code string, submitted time.Time) {
	if s.ctx.Err() != nil {
		return
	}
	text := Decode(m, s.cfg.Load().Alphabet)
	if r := []rune(text); len(r) > 20 {
		text = string(r[:20])
	}
	const day = "0601021504"
	good := "001"
	if state != "DELIVRD" {
		good = "000"
	}
	body := latin1(fmt.Sprintf("id:%s sub:001 dlvrd:%s submit date:%s done date:%s stat:%s err:%s text:%s", id, good, submitted.Format(day), time.Now().Format(day), state, code, text))
	d := &SM{SourceTON: m.DestTON, SourceNPI: m.DestNPI, Source: m.Dest, DestTON: m.SourceTON, DestNPI: m.SourceNPI, Dest: m.Source, ESM: 0x04, Message: body[:min(len(body), 254)],
		TLVs: []TLV{{tagReceiptedID, append([]byte(id), 0)}}}
	if c := stateCodes[state]; c != 0 {
		d.TLVs = append(d.TLVs, TLV{tagMessageState, []byte{c}})
	}
	sent := s.deliver(x, x.id, d)
	s.mu.Lock()
	if sent {
		s.stats.Reports++
		s.stats.States[state]++
	} else {
		s.stats.Undelivered++
	}
	s.mu.Unlock()
}

// deliver sends to the bind of the message, or to another receiver of the same system id.
func (s *SMSC) deliver(first *session, id string, m *SM) bool {
	body, err := m.encode()
	if err != nil {
		return false
	}
	p := &PDU{Cmd: DeliverSM, Body: body}
	if first != nil && first.cmd == BindTransceiver && first.link.put(p, true) {
		return true
	}
	s.mu.Lock()
	var l []*session
	for c := range s.conns {
		if (c.cmd == BindTransceiver || c.cmd == BindReceiver) && (id == "" || c.id == id) {
			l = append(l, c)
		}
	}
	s.mu.Unlock()
	rand.Shuffle(len(l), func(i, j int) { l[i], l[j] = l[j], l[i] })
	for _, c := range l {
		if c.link.put(p, true) {
			return true
		}
	}
	return false
}

// Incoming acts like a phone that sends a message to the application.
func (s *SMSC) Incoming(systemID, from, to, text string) error {
	m, err := Encode(text, "auto", "udh", nil)
	if err != nil {
		return err
	}
	for _, p := range m.Parts {
		if !s.deliver(nil, systemID, &SM{SourceTON: 1, SourceNPI: 1, Source: from, DestTON: 1, DestNPI: 1, Dest: to, ESM: p.ESM, DataCoding: m.DataCoding, Message: p.Data, TLVs: p.TLVs}) {
			return model.Errf(409, "Nobody is connected who can receive messages (a TRX or RX bind is needed)")
		}
	}
	return nil
}

func encodingName(dc byte) string {
	switch dc {
	case 0:
		return "GSM-7"
	case 1:
		return "ASCII"
	case 3:
		return "Latin-1"
	case 8:
		return "UCS-2"
	case 2, 4:
		return "Binary"
	}
	return fmt.Sprintf("0x%02X", dc)
}

// keep records a message when all its parts are there.
func (s *SMSC) keep(system string, m *SM, id string, status uint32, state string, cfg *SMSCConfig) {
	r := Received{At: time.Now(), SystemID: system, From: m.Source, To: m.Dest, Text: Decode(m, cfg.Alphabet), Encoding: encodingName(m.DataCoding), DataCoding: m.DataCoding, Parts: 1, IDs: []string{}, Status: StatusName(status), Report: state, refused: status != 0}
	if id != "" {
		r.IDs = append(r.IDs, id)
	}
	c := m.concat()
	s.mu.Lock()
	if c != nil && c.total > 1 {
		k := strings.Join([]string{system, m.Source, m.Dest, strconv.Itoa(int(c.ref))}, "\x00")
		g := s.parts[k]
		if g == nil || g.total != c.total {
			g = &gathering{r: r, texts: map[byte]string{}, ids: map[byte]string{}, total: c.total}
			s.parts[k] = g
		}
		g.texts[c.part], g.ids[c.part], g.last = r.Text, id, r.At
		if r.refused {
			g.r.Status, g.r.refused = r.Status, true
		}
		if state != "" && state != "DELIVRD" {
			g.r.Report = state
		}
		if len(g.texts) < int(c.total) {
			s.mu.Unlock()
			return
		}
		delete(s.parts, k)
		r = g.finish()
	}
	r = s.store(r)
	s.mu.Unlock()
	s.Message(r)
}

func (g *gathering) finish() Received {
	r := g.r
	var sb strings.Builder
	r.IDs = []string{}
	for i := 1; i <= int(g.total); i++ {
		sb.WriteString(g.texts[byte(i)])
		if id := g.ids[byte(i)]; id != "" {
			r.IDs = append(r.IDs, id)
		}
	}
	r.Text, r.Parts, r.At, r.Missing = sb.String(), int(g.total), g.last, int(g.total)-len(g.texts)
	return r
}

// store adds a message to the list. The caller holds mu.
func (s *SMSC) store(r Received) Received {
	s.n++
	r.N = s.n
	s.stats.Messages++
	if s.last = append(s.last, r); len(s.last) > 2*keptMessages {
		s.last = append([]Received{}, s.last[keptMessages:]...)
	}
	return r
}

func (s *SMSC) sweep(now time.Time) {
	var done []Received
	s.mu.Lock()
	for k, g := range s.parts {
		if now.Sub(g.last) > time.Minute {
			delete(s.parts, k)
			done = append(done, s.store(g.finish()))
		}
	}
	s.mu.Unlock()
	for _, r := range done {
		s.Message(r)
	}
}
