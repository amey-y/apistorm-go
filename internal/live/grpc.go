package live

import (
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

// Call is a gRPC request with every variable filled in.
type Call struct {
	Target      string
	TLS         bool
	Insecure    bool
	Metadata    []engine.Header
	ProtoSource string // reflection or proto
	Protos      []Proto
	Refresh     bool // ask the server again

	Service, Method string
	Message         string // JSON
	NoFirst         bool   // open the stream without sending the message
	Live            bool   // show a server stream while it runs
	Timeout         time.Duration
}

// Reply is the result of a finished call.
type Reply struct {
	Code          int               `json:"code"`
	Status        string            `json:"status"`
	Message       string            `json:"message"`
	Details       []json.RawMessage `json:"details,omitempty"`
	Headers       map[string]string `json:"headers"`
	Trailers      map[string]string `json:"trailers"`
	TimeMs        float64           `json:"timeMs"`
	Messages      []json.RawMessage `json:"messages"`
	Truncated     bool              `json:"truncated,omitempty"`
	RequestBytes  int               `json:"requestBytes"`
	ResponseBytes int               `json:"responseBytes"`
	Metadata      []engine.Header   `json:"metadata"`
	Target        string            `json:"target"`
	TLS           bool              `json:"tls"`
	Path          string            `json:"path"`
}

/* ------------------------------------------------------------- connections */

type channel struct {
	cc    *grpc.ClientConn
	users int
	last  time.Time
}

// channels keeps connections open between calls, so that the shown time is the one of the call.
type channels struct {
	mu sync.Mutex
	m  map[string]*channel
}

func (c *channels) get(target string, useTLS, skipVerify bool) (*grpc.ClientConn, func(), error) {
	key := fmt.Sprintf("%s %v %v", target, useTLS, skipVerify)
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.m == nil {
		c.m = map[string]*channel{}
	}
	x := c.m[key]
	if x == nil {
		cred := insecure.NewCredentials()
		if useTLS {
			cred = credentials.NewTLS(&tls.Config{InsecureSkipVerify: skipVerify}) // chosen per request, like curl -k
		}
		cc, err := grpc.NewClient("passthrough:///"+target, grpc.WithTransportCredentials(cred), grpc.WithUserAgent("ApiStorm/"+engine.Version), grpc.WithNoProxy(),
			grpc.WithDisableRetry(), grpc.WithDisableServiceConfig(), grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(maxMessage), grpc.MaxCallSendMsgSize(maxMessage)),
			grpc.WithConnectParams(grpc.ConnectParams{MinConnectTimeout: dialTime}))
		if err != nil {
			return nil, nil, model.Errf(400, "%v", err)
		}
		x = &channel{cc: cc}
		c.m[key] = x
	}
	x.users++
	// after a failure the library waits before it connects again, but the user just asked for it
	x.cc.ResetConnectBackoff()
	var once sync.Once
	return x.cc, func() {
		once.Do(func() { c.mu.Lock(); x.users--; x.last = time.Now(); c.mu.Unlock() })
	}, nil
}

// sweep closes what nobody used for a while.
func (c *channels) sweep(age time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, x := range c.m {
		if age == 0 || x.users == 0 && time.Since(x.last) > age {
			x.cc.Close()
			delete(c.m, k)
		}
	}
}

var hasPort = regexp.MustCompile(`:\d+$`)

// Target turns what the user typed into host:port.
func Target(raw string, useTLS bool) (string, error) {
	t := strings.TrimSpace(raw)
	if _, rest, found := strings.Cut(t, "://"); found {
		t = rest
	}
	t = strings.TrimRight(t, "/")
	if t == "" {
		return "", model.Errf(400, "Enter the gRPC server address as host:port")
	}
	if strings.Contains(t, "{{") {
		return "", model.Errf(400, "Unresolved variable in the address: %s (select an environment that defines it)", t)
	}
	if strings.ContainsAny(t, "/ ") {
		return "", model.Errf(400, "The gRPC address is just host:port, without a path")
	}
	if hasPort.MatchString(t) && (strings.Count(t, ":") == 1 || strings.Contains(t, "]:")) {
		return t, nil
	}
	port := "80"
	if useTLS {
		port = "443"
	}
	return net.JoinHostPort(strings.Trim(t, "[]"), port), nil
}

func outgoing(ctx context.Context, md []engine.Header) (context.Context, []engine.Header, error) {
	out, sent := metadata.MD{}, []engine.Header{}
	for _, h := range md {
		k, v := strings.ToLower(strings.TrimSpace(h[0])), h[1]
		if k == "" || strings.HasPrefix(k, "grpc-") || strings.HasPrefix(k, ":") {
			continue
		}
		switch k { // the protocol sets these
		case "content-type", "content-length", "host", "user-agent", "accept", "accept-encoding", "te", "connection":
			continue
		}
		sent = append(sent, engine.Header{k, v})
		if strings.HasSuffix(k, "-bin") {
			raw := strings.TrimRight(strings.TrimSpace(v), "=")
			b, err := base64.RawStdEncoding.DecodeString(raw)
			if err != nil {
				return nil, nil, model.Errf(400, "The metadata %s must be base64, because its name ends with -bin", k)
			}
			v = string(b)
		} else if strings.ContainsFunc(v, func(r rune) bool { return r > unicode.MaxASCII || r < ' ' }) {
			return nil, nil, model.Errf(400, "The metadata %s contains characters that gRPC does not allow (plain ASCII only, or a name that ends with -bin and base64)", k)
		}
		out.Append(k, v)
	}
	return metadata.NewOutgoingContext(ctx, out), sent, nil
}

func incoming(md metadata.MD) map[string]string {
	out := map[string]string{}
	for k, vs := range md {
		if strings.HasSuffix(k, "-bin") {
			enc := make([]string, len(vs))
			for i, v := range vs {
				enc[i] = base64.StdEncoding.EncodeToString([]byte(v))
			}
			vs = enc
		}
		out[k] = strings.Join(vs, ", ")
	}
	return out
}

// statusName gives the name of the gRPC documentation, like NOT_FOUND.
func statusName(c codes.Code) string {
	if c == codes.OK {
		return "OK"
	}
	if c > codes.Unauthenticated {
		return fmt.Sprintf("CODE_%d", c)
	}
	var b strings.Builder
	for i, r := range c.String() {
		if i > 0 && unicode.IsUpper(r) {
			b.WriteByte('_')
		}
		b.WriteRune(unicode.ToUpper(r))
	}
	if c == codes.Canceled {
		return "CANCELLED"
	}
	return b.String()
}

func explainGRPC(err error) string {
	st := status.Convert(err)
	return statusName(st.Code()) + ": " + hint(st)
}

// hint adds what usually causes a failed connection.
func hint(st *status.Status) string {
	m := st.Message()
	if st.Code() != codes.Unavailable {
		return m
	}
	switch {
	case strings.Contains(m, "first record does not look like a TLS handshake"):
		return "the server does not use TLS. Turn off TLS next to the address"
	case strings.Contains(m, "error reading server preface"):
		return "the server did not answer as a gRPC server. If it uses TLS, turn on TLS next to the address (" + m + ")"
	case strings.Contains(m, "missing selected ALPN property"):
		return "the server does not offer HTTP/2 over TLS, so it cannot speak gRPC at this port"
	}
	return m
}

/* ------------------------------------------------------------------- calls */

// spec of a call, kept for a while.
func (m *Manager) spec(ctx context.Context, cc *grpc.ClientConn, target string, c *Call) (*spec, error) {
	if c.ProtoSource == "proto" {
		key := protoKey(c.Protos)
		if s := m.specs.get(key, 0); s != nil {
			return s, nil
		}
		s, err := compile(ctx, c.Protos)
		if err == nil {
			m.specs.put(key, s)
		}
		return s, err
	}
	key := fmt.Sprintf("reflection %s %v", target, c.TLS)
	if s := m.specs.get(key, 5*time.Minute); s != nil && !c.Refresh {
		return s, nil
	}
	s, err := reflect(ctx, cc)
	if err == nil {
		m.specs.put(key, s)
	}
	return s, err
}

// Describe lists the services of a server or of .proto files.
func (m *Manager) Describe(ctx context.Context, c *Call) ([]Service, error) {
	if c.ProtoSource == "proto" {
		s, err := m.spec(ctx, nil, "", c)
		if err != nil {
			return nil, err
		}
		return s.describe(), nil
	}
	target, err := Target(c.Target, c.TLS)
	if err != nil {
		return nil, err
	}
	ctx, _, err = outgoing(ctx, c.Metadata)
	if err != nil {
		return nil, err
	}
	cc, done, err := m.conns.get(target, c.TLS, c.Insecure)
	if err != nil {
		return nil, err
	}
	defer done()
	s, err := m.spec(ctx, cc, target, c)
	if err != nil {
		return nil, err
	}
	return s.describe(), nil
}

type rpc struct {
	s      *spec
	method protoreflect.MethodDescriptor
	path   string
	target string
	first  *dynamicpb.Message
	sent   []engine.Header
}

// Invoke makes a call. Streams of the client, and live ones, give a Session, the others a Reply.
func (m *Manager) Invoke(ctx context.Context, c *Call, o Opening) (*Reply, *Session, error) {
	target, err := Target(c.Target, c.TLS)
	if err != nil {
		return nil, nil, err
	}
	out, sent, err := outgoing(ctx, c.Metadata)
	if err != nil {
		return nil, nil, err
	}
	cc, done, err := m.conns.get(target, c.TLS, c.Insecure)
	if err != nil {
		return nil, nil, err
	}
	s, err := m.spec(out, cc, target, c)
	if err != nil {
		done()
		return nil, nil, err
	}
	call := &rpc{s: s, target: target, path: "/" + c.Service + "/" + c.Method, sent: sent}
	if call.method, err = s.method(c.Service, c.Method); err == nil {
		call.first, err = s.decode(call.method.Input(), []byte(or(strings.TrimSpace(c.Message), "{}")))
	}
	if err != nil {
		done()
		return nil, nil, err
	}
	if call.method.IsStreamingClient() || call.method.IsStreamingServer() && c.Live {
		x, err := m.stream(ctx, cc, call, c, o, done)
		return nil, x, err
	}
	defer done()
	return call.unary(out, cc, c), nil, nil
}

// every call is made as a stream in both directions: on the wire there is no difference
var streamDesc = &grpc.StreamDesc{ClientStreams: true, ServerStreams: true}

const (
	maxReplies     = 1000 // of a stream that is collected
	maxReplyVolume = 64 << 20
)

func (r *rpc) unary(ctx context.Context, cc *grpc.ClientConn, c *Call) *Reply {
	timeout := c.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	out := &Reply{Messages: []json.RawMessage{}, RequestBytes: proto.Size(r.first), Metadata: r.sent, Target: r.target, TLS: c.TLS, Path: r.path, Headers: map[string]string{}, Trailers: map[string]string{}}
	start := time.Now()
	var end time.Time
	err := func() error {
		st, err := cc.NewStream(ctx, streamDesc, r.path)
		if err != nil {
			end = time.Now()
			return err
		}
		if err := st.SendMsg(r.first); err != nil && err != io.EOF {
			return err
		}
		_ = st.CloseSend()
		for {
			m := dynamicpb.NewMessage(r.method.Output())
			if err = st.RecvMsg(m); err != nil {
				break
			}
			if len(out.Messages) >= maxReplies || out.ResponseBytes > maxReplyVolume {
				out.Truncated = true
				cancel()
				err = io.EOF
				break
			}
			out.ResponseBytes += proto.Size(m)
			out.Messages = append(out.Messages, r.s.encode(m))
		}
		end = time.Now()
		if h, err := st.Header(); err == nil {
			out.Headers = incoming(h)
		}
		out.Trailers = incoming(st.Trailer())
		if err == io.EOF {
			return nil
		}
		return err
	}()
	if end.IsZero() {
		end = time.Now()
	}
	out.TimeMs = float64(end.Sub(start).Microseconds()/10) / 100
	st := status.Convert(err)
	out.Code, out.Status, out.Message, out.Details = int(st.Code()), statusName(st.Code()), hint(st), r.details(st)
	if st.Code() == codes.OK && !r.method.IsStreamingServer() && len(out.Messages) == 0 {
		out.Message = "The server reported success but sent no message"
	}
	return out
}

// details are the structured parts of an error, like the list of wrong fields.
func (r *rpc) details(st *status.Status) []json.RawMessage {
	var out []json.RawMessage
	for _, a := range st.Proto().GetDetails() {
		out = append(out, r.s.encode(a))
	}
	return out
}

type grpcConn struct {
	s    *Session
	r    *rpc
	st   grpc.ClientStream
	mu   sync.Mutex // messages must be sent one after another
	done bool
}

func (m *Manager) stream(ctx context.Context, cc *grpc.ClientConn, r *rpc, c *Call, o Opening, done func()) (*Session, error) {
	scheme := "grpc"
	if c.TLS {
		scheme = "grpcs"
	}
	s, err := m.create("grpc", scheme+"://"+r.target+r.path, o)
	if err != nil {
		done()
		return nil, err
	}
	run, _, err := outgoing(s.ctx, c.Metadata)
	cancel := func() {}
	if err == nil && c.Live && !r.method.IsStreamingClient() && c.Timeout > 0 {
		run, cancel = context.WithTimeout(run, c.Timeout)
	}
	fail := func(err error) (*Session, error) {
		cancel()
		s.drop()
		done()
		return nil, err
	}
	if err != nil {
		return fail(err)
	}
	stop := context.AfterFunc(ctx, func() { s.cancel(nil) }) // the user gave up while connecting
	start := time.Now()
	st, err := cc.NewStream(run, streamDesc, r.path)
	if err != nil || !stop() {
		if err == nil {
			err = status.Error(codes.Canceled, "cancelled")
		}
		return fail(model.Errf(502, "%s", explainGRPC(err)))
	}
	g := &grpcConn{s: s, r: r, st: st}
	s.opened(g, &Info{Method: r.path, ClientStreaming: r.method.IsStreamingClient(), ServerStreaming: r.method.IsStreamingServer()})
	if !c.NoFirst {
		_, _ = g.write(r.first) // if it fails, the reason comes from the server below
	}
	if !r.method.IsStreamingClient() {
		if g.end() == nil {
			s.push(Event{Type: "half-close", Dir: "out"})
		}
	}
	go func() {
		defer done()
		defer cancel()
		if h, err := st.Header(); err == nil && h != nil {
			s.push(Event{Type: "headers", Headers: incoming(h)})
		}
		for {
			m := dynamicpb.NewMessage(r.method.Output())
			if err = st.RecvMsg(m); err != nil {
				break
			}
			e := payload("in", []byte(pretty(r.s.encode(m))), false)
			e.Size = proto.Size(m)
			s.push(e)
		}
		if err == io.EOF {
			err = nil
		}
		end := status.Convert(err)
		code, state := int(end.Code()), "closed"
		if code != 0 {
			state = "error"
		}
		msg := hint(end)
		if s.ctx.Err() != nil {
			if cause := context.Cause(s.ctx); !errors.Is(cause, context.Canceled) {
				msg = cause.Error()
			} else if s.m.ctx.Err() == nil {
				msg = "cancelled by you"
			}
		}
		s.finish(state, Event{Code: &code, Status: statusName(end.Code()), Message: msg, Details: r.details(end), Trailers: incoming(st.Trailer()), TimeMs: *since(start)})
	}()
	return s, nil
}

func (g *grpcConn) write(m *dynamicpb.Message) (int, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return 0, model.Errf(409, "The stream was already ended on this side")
	}
	e := payload("out", []byte(pretty(g.r.s.encode(m))), false)
	e.Size = proto.Size(m)
	return g.s.sending(e, func() error {
		err := g.st.SendMsg(m)
		if err == io.EOF {
			return model.Errf(409, "The server has ended the call")
		} else if err != nil {
			return model.Errf(502, "Not sent: %s", explainGRPC(err))
		}
		return nil
	})
}

func (g *grpcConn) send(_ context.Context, m Message) (int, error) {
	raw := []byte(m.JSON)
	if len(raw) == 0 {
		raw = []byte(m.Data)
	}
	if v, err := ojson.Parse(raw); err == nil {
		if s, isText := v.(string); isText {
			raw = []byte(s)
		}
	}
	msg, err := g.r.s.decode(g.r.method.Input(), []byte(or(strings.TrimSpace(string(raw)), "{}")))
	if err != nil {
		return 0, err
	}
	return g.write(msg)
}

func (*grpcConn) ping(context.Context) error {
	return model.Errf(400, "Only WebSockets can be pinged")
}

func (g *grpcConn) end() error {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.done {
		return model.Errf(409, "The stream was already ended on this side")
	}
	g.done = true
	_ = g.st.CloseSend()
	return nil
}

func (g *grpcConn) close(int, string) { g.s.cancel(nil) }
