package engine

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/zstd"
)

var Version = "2.0.0"

// Timings are milliseconds; nil means the step did not happen.
type Timings struct {
	DNS      *float64 `json:"dns"`
	Connect  *float64 `json:"connect"`
	TLS      *float64 `json:"tls"`
	TTFB     *float64 `json:"ttfb"`
	Download *float64 `json:"download"`
	Total    float64  `json:"total"`
}

type Redirect struct {
	Status   int    `json:"status"`
	URL      string `json:"url"`
	Location string `json:"location"`
}

type Response struct {
	Status      int
	StatusText  string
	HTTPVersion string
	Headers     []Header // sorted by name
	Body        []byte   // decompressed
	Truncated   bool
	BytesIn     int64 // as received, before decompression
	BytesOut    int64
	Reused      bool
	Timings     Timings
	Redirects   []Redirect
	FinalURL    string
	Err         string // set when no complete response arrived
	ErrCode     string
}

func (r *Response) Header(name string) (string, bool) {
	var vals []string
	for _, h := range r.Headers {
		if strings.EqualFold(h[0], name) {
			vals = append(vals, h[1])
		}
	}
	return strings.Join(vals, ", "), vals != nil
}

type SendOpts struct {
	Ctx      context.Context
	Timeout  time.Duration
	Follow   bool
	Insecure bool
	HTTP1    bool
	Pool     *Pool  // nil uses the shared one
	Origin   string // marks requests to ApiStorm's own receiver, so they are not taken for callbacks
	Discard  bool   // count the body but do not keep it
	MaxBody  int64
	Allow    func(host string) error // refuses hosts, also after redirects
}

// Pool holds connections. Load tests use their own, so that they never disturb single sends.
type Pool struct {
	mu        sync.Mutex
	m         map[[2]bool]*http.Transport
	keepAlive bool
	maxConns  int
}

func NewPool(keepAlive bool, maxConns int) *Pool {
	return &Pool{m: map[[2]bool]*http.Transport{}, keepAlive: keepAlive, maxConns: maxConns}
}

var shared = NewPool(true, 64)

func (p *Pool) transport(insecure, http1 bool) *http.Transport {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := [2]bool{insecure, http1}
	if t := p.m[k]; t != nil {
		return t
	}
	t := &http.Transport{
		DialContext:           (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext,
		TLSClientConfig:       &tls.Config{InsecureSkipVerify: insecure}, // chosen per request, like curl -k
		DisableKeepAlives:     !p.keepAlive,
		DisableCompression:    true, // decompressed here, to count the received bytes
		MaxIdleConns:          0,
		MaxIdleConnsPerHost:   max(p.maxConns, 2),
		IdleConnTimeout:       60 * time.Second,
		ExpectContinueTimeout: time.Second,
		ForceAttemptHTTP2:     !http1,
	}
	if http1 {
		t.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	p.m[k] = t
	return t
}

func (p *Pool) Close() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, t := range p.m {
		t.CloseIdleConnections()
	}
}

var selfHosts sync.Map // host:port of this app's own receivers

func SetSelfHosts(hosts []string) {
	selfHosts.Clear()
	for _, h := range hosts {
		selfHosts.Store(strings.ToLower(h), true)
	}
}

const OriginHeader = "X-ApiStorm-Origin"

func round(f float64) float64 { return math.Round(f*100) / 100 }

func ms(d time.Duration) float64 { return round(float64(d) / float64(time.Millisecond)) }

func msp(d time.Duration) *float64 { f := ms(max(d, 0)); return &f }

// Send performs the request and follows redirects. Failures are reported in Response.Err.
func Send(p *Prepared, o SendOpts) *Response {
	if o.Ctx == nil {
		o.Ctx = context.Background()
	}
	if o.Timeout <= 0 {
		o.Timeout = 30 * time.Second
	}
	if o.MaxBody <= 0 {
		o.MaxBody = 20 << 20
	}
	cur := *p
	var redirects []Redirect
	total := 0.0
	for i := 0; ; i++ {
		r := once(&cur, o)
		total += r.Timings.Total
		r.Timings.Total, r.Redirects, r.FinalURL = round(total), redirects, cur.URL
		loc, _ := r.Header("Location")
		if r.Err != "" || !o.Follow || loc == "" || i >= 10 || !slices.Contains([]int{301, 302, 303, 307, 308}, r.Status) {
			return r
		}
		from, err := url.Parse(cur.URL)
		if err != nil {
			return r
		}
		to, err := from.Parse(loc)
		if err != nil || (to.Scheme != "http" && to.Scheme != "https") {
			return r
		}
		redirects = append(redirects, Redirect{r.Status, cur.URL, loc})
		next := Prepared{Method: cur.Method, URL: to.String(), Body: cur.Body}
		toGet := r.Status == 303 && cur.Method != "HEAD" || (r.Status == 301 || r.Status == 302) && cur.Method == "POST"
		if toGet {
			next.Method, next.Body = "GET", nil
		}
		// credentials must not leak to another host, nor from https to http
		other := !strings.EqualFold(from.Host, to.Host) || from.Scheme == "https" && to.Scheme == "http"
		for _, h := range cur.Headers {
			k := strings.ToLower(h[0])
			if k == "host" && other || toGet && strings.HasPrefix(k, "content-") || other && (k == "authorization" || k == "cookie") {
				continue
			}
			next.Headers = append(next.Headers, h)
		}
		cur = next
	}
}

var errTimeout = errors.New("timeout")

type trace struct {
	mu                          sync.Mutex
	dns, connect, tls, first    time.Time
	dnsStart, connStart, tlsBeg time.Time
	reused                      bool
}

// newRequest is what Send and Open put on the wire.
func newRequest(ctx context.Context, p *Prepared, o SendOpts) (*http.Request, error) {
	var body io.Reader
	if p.Body != nil {
		body = bytes.NewReader(p.Body)
	}
	req, err := http.NewRequestWithContext(ctx, p.Method, p.URL, body)
	if err != nil {
		return nil, err
	}
	for _, h := range p.Headers {
		if h[0] == "" {
			continue
		}
		if strings.EqualFold(h[0], "host") {
			req.Host = h[1]
			continue
		}
		// a plain map write keeps the spelling the user typed
		req.Header[h[0]] = append(req.Header[h[0]], h[1])
	}
	for _, d := range [][2]string{{"User-Agent", "ApiStorm/" + Version}, {"Accept", "*/*"}, {"Accept-Encoding", "gzip, deflate, br, zstd"}} {
		if !p.hasHeader(d[0]) {
			req.Header.Set(d[0], d[1])
		}
	}
	if !p.hasHeader("user-agent") {
		// already set above
	} else if req.Header.Get("User-Agent") == "" {
		// net/http only looks at the canonical spelling and would add its own value
		req.Header.Set("User-Agent", p.Header("user-agent"))
	}
	if _, own := selfHosts.Load(strings.ToLower(req.URL.Host)); own {
		req.Header.Set(OriginHeader, or(o.Origin, "send"))
	}
	return req, nil
}

// Open sends a request and leaves the reply open, for streams. The caller closes the body and ends the stream with ctx.
func Open(ctx context.Context, p *Prepared, o SendOpts) (*http.Response, error) {
	req, err := newRequest(ctx, p, o)
	if err != nil {
		return nil, err
	}
	return Transport(o.Insecure, o.HTTP1).RoundTrip(req)
}

// Transport is the shared one for single connections.
func Transport(insecure, http1 bool) *http.Transport { return shared.transport(insecure, http1) }

// Explain puts a connection error into words, with a code like ECONNREFUSED in front.
func Explain(err error) string {
	msg, _ := describe(err, context.Background(), 0)
	return msg
}

func once(p *Prepared, o SendOpts) *Response {
	start := time.Now()
	res := &Response{BytesOut: int64(len(p.Body))}
	fail := func(err error, ctx context.Context) *Response {
		res.Err, res.ErrCode = describe(err, ctx, o.Timeout)
		res.Status = 0
		res.Timings = Timings{Total: ms(time.Since(start))}
		return res
	}
	ctx, cancel := context.WithTimeoutCause(o.Ctx, o.Timeout, errTimeout)
	defer cancel()

	var tr trace
	stamp := func(t *time.Time) { tr.mu.Lock(); *t = time.Now(); tr.mu.Unlock() }
	ctx = httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn:              func(i httptrace.GotConnInfo) { tr.mu.Lock(); tr.reused = i.Reused; tr.mu.Unlock() },
		DNSStart:             func(httptrace.DNSStartInfo) { stamp(&tr.dnsStart) },
		DNSDone:              func(httptrace.DNSDoneInfo) { stamp(&tr.dns) },
		ConnectStart:         func(string, string) { stamp(&tr.connStart) },
		ConnectDone:          func(string, string, error) { stamp(&tr.connect) },
		TLSHandshakeStart:    func() { stamp(&tr.tlsBeg) },
		TLSHandshakeDone:     func(tls.ConnectionState, error) { stamp(&tr.tls) },
		GotFirstResponseByte: func() { stamp(&tr.first) },
	})
	req, err := newRequest(ctx, p, o)
	if err != nil {
		return fail(err, ctx)
	}
	if o.Allow != nil {
		if err := o.Allow(req.URL.Hostname()); err != nil {
			return fail(err, ctx)
		}
	}
	pool := o.Pool
	if pool == nil {
		pool = shared
	}
	hr, err := pool.transport(o.Insecure, o.HTTP1).RoundTrip(req)
	if err != nil {
		return fail(err, ctx)
	}
	defer hr.Body.Close()
	count := &counter{r: hr.Body}
	if o.Discard {
		_, err = io.Copy(io.Discard, count)
	} else {
		var buf bytes.Buffer
		if hr.ContentLength > 0 {
			buf.Grow(int(min(hr.ContentLength, o.MaxBody)) + 512)
		}
		if _, err = io.Copy(&buf, io.LimitReader(count, o.MaxBody)); err == nil {
			var rest int64
			rest, err = io.Copy(io.Discard, count)
			res.Truncated = rest > 0
		}
		res.Body = decompress(buf.Bytes(), hr.Header.Get("Content-Encoding"), o.MaxBody, &res.Truncated)
	}
	res.BytesIn = count.n
	if err != nil {
		return fail(err, ctx)
	}
	end := time.Now()
	res.Status = hr.StatusCode
	res.StatusText = strings.TrimSpace(strings.TrimPrefix(hr.Status, fmt.Sprint(hr.StatusCode)))
	if res.StatusText == "" {
		res.StatusText = http.StatusText(hr.StatusCode)
	}
	res.HTTPVersion = fmt.Sprintf("%d.%d", hr.ProtoMajor, hr.ProtoMinor)
	names := make([]string, 0, len(hr.Header))
	for k := range hr.Header {
		names = append(names, k)
	}
	sort.Strings(names)
	for _, k := range names {
		for _, v := range hr.Header[k] {
			res.Headers = append(res.Headers, Header{k, v})
		}
	}

	tr.mu.Lock()
	defer tr.mu.Unlock()
	res.Reused = tr.reused
	from := start
	if !tr.reused {
		if !tr.dns.IsZero() && !tr.dnsStart.IsZero() {
			res.Timings.DNS, from = msp(tr.dns.Sub(tr.dnsStart)), tr.dns
		}
		if !tr.connect.IsZero() && !tr.connStart.IsZero() {
			res.Timings.Connect, from = msp(tr.connect.Sub(tr.connStart)), tr.connect
		}
		if !tr.tls.IsZero() && !tr.tlsBeg.IsZero() {
			res.Timings.TLS, from = msp(tr.tls.Sub(tr.tlsBeg)), tr.tls
		}
	}
	if !tr.first.IsZero() {
		res.Timings.TTFB, res.Timings.Download = msp(tr.first.Sub(from)), msp(end.Sub(tr.first))
	}
	res.Timings.Total = ms(end.Sub(start))
	return res
}

type counter struct {
	r io.Reader
	n int64
}

func (c *counter) Read(b []byte) (int, error) {
	n, err := c.r.Read(b)
	c.n += int64(n)
	return n, err
}

// decompress returns the input unchanged when it cannot be decoded.
func decompress(b []byte, enc string, limit int64, truncated *bool) []byte {
	if len(b) == 0 {
		return b
	}
	var r io.Reader
	var err error
	switch strings.ToLower(strings.TrimSpace(enc)) {
	case "gzip", "x-gzip":
		r, err = gzip.NewReader(bytes.NewReader(b))
	case "br":
		r = brotli.NewReader(bytes.NewReader(b))
	case "deflate":
		if r, err = zlib.NewReader(bytes.NewReader(b)); err != nil {
			r, err = flate.NewReader(bytes.NewReader(b)), nil
		}
	case "zstd":
		var z *zstd.Decoder
		if z, err = zstd.NewReader(bytes.NewReader(b), zstd.WithDecoderConcurrency(1), zstd.WithDecoderMaxMemory(uint64(limit)+1<<20)); err == nil {
			defer z.Close()
			r = z
		}
	default:
		return b
	}
	if err != nil {
		return b
	}
	out, err := io.ReadAll(io.LimitReader(r, limit+1))
	if int64(len(out)) > limit {
		*truncated = true
		return out[:limit]
	}
	if err != nil && !*truncated {
		return b
	}
	return out
}

// describe explains a network error with the codes people search for.
func describe(err error, ctx context.Context, timeout time.Duration) (msg, code string) {
	if errors.Is(context.Cause(ctx), errTimeout) || errors.Is(err, os.ErrDeadlineExceeded) {
		return fmt.Sprintf("ETIMEDOUT: Timeout after %d ms", timeout.Milliseconds()), "ETIMEDOUT"
	}
	if errors.Is(err, context.Canceled) {
		return "ECANCELLED: Request cancelled", "ECANCELLED"
	}
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	var (
		dns     *net.DNSError
		unknown x509.UnknownAuthorityError
		host    x509.HostnameError
		invalid x509.CertificateInvalidError
		record  tls.RecordHeaderError
	)
	switch {
	case errors.As(err, &dns):
		code = "ENOTFOUND"
		if dns.IsTemporary {
			code = "EAI_AGAIN"
		}
		return code + ": cannot resolve host " + dns.Name, code
	case errors.Is(err, syscall.ECONNREFUSED):
		code = "ECONNREFUSED"
	case errors.Is(err, syscall.ECONNRESET), errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		code = "ECONNRESET"
	case errors.Is(err, syscall.EHOSTUNREACH):
		code = "EHOSTUNREACH"
	case errors.Is(err, syscall.ENETUNREACH):
		code = "ENETUNREACH"
	case errors.Is(err, syscall.EMFILE):
		code = "EMFILE"
	case errors.As(err, &unknown):
		code = "SELF_SIGNED_CERT_OR_UNKNOWN_CA"
	case errors.As(err, &host):
		code = "CERT_HOSTNAME_MISMATCH"
	case errors.As(err, &invalid):
		code = "CERT_INVALID"
	case errors.As(err, &record):
		return "EPROTO: the server did not answer with TLS (is this an http:// address?)", "EPROTO"
	default:
		return err.Error(), "ERROR"
	}
	return code + ": " + err.Error(), code
}
