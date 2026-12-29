package live

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/coder/websocket"
	"google.golang.org/genproto/googleapis/rpc/errdetails"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"
	"google.golang.org/protobuf/types/dynamicpb"

	"google.golang.org/grpc/reflection"
	reflectionpb "google.golang.org/grpc/reflection/grpc_reflection_v1"

	"apistorm/internal/engine"
)

type bench struct {
	t *testing.T
	*Manager
	mu   sync.Mutex
	sent []Update
}

func start(t *testing.T) *bench {
	ctx, cancel := context.WithCancel(t.Context())
	b := &bench{t: t}
	b.Manager = New(ctx, func(_ string, u Update) { b.mu.Lock(); b.sent = append(b.sent, u); b.mu.Unlock() }, func(string) bool { return true })
	t.Cleanup(func() { cancel(); b.Wait() })
	return b
}

// until waits for an event and returns the log up to now.
func (b *bench) until(id string, what string, f func(Event) bool) []Event {
	b.t.Helper()
	var s *Session
	for end := time.Now().Add(10 * time.Second); time.Now().Before(end); time.Sleep(2 * time.Millisecond) {
		var err error
		if s, err = b.Get("u", id); err != nil {
			b.t.Fatal(err)
		}
		for _, e := range s.Log {
			if f(e) {
				return s.Log
			}
		}
	}
	j, _ := json.MarshalIndent(s, "", " ")
	b.t.Fatalf("no %s in %s", what, j)
	return nil
}

func ended(e Event) bool { return e.Type == "close" || e.Type == "error" }

func line(l []Event) string {
	var out []string
	for _, e := range l {
		s := e.Type
		if e.Dir != "" {
			s += " " + e.Dir
		}
		if e.Event != "" {
			s += " " + e.Event
		}
		if e.ID != "" {
			s += "#" + e.ID
		}
		if e.Data != "" {
			s += "=" + strings.Join(strings.Fields(e.Data), "")
		}
		if e.Code != nil {
			s += fmt.Sprintf(" %d", *e.Code)
		}
		if e.Reason != "" {
			s += " " + e.Reason
		}
		if e.Message != "" {
			s += " " + e.Message
		}
		out = append(out, s)
	}
	return strings.Join(out, "\n")
}

func eq(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

var me = Opening{User: "u", ClientID: "tab", Name: "test"}

func TestWebSocket(t *testing.T) {
	b := start(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") != "secret" {
			http.Error(w, "who are you?", 401)
			return
		}
		c, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"v2.sms"}, InsecureSkipVerify: true})
		if err != nil {
			return
		}
		c.SetReadLimit(-1)
		for {
			typ, d, err := c.Read(r.Context())
			switch {
			case err != nil:
				return
			case string(d) == "bye":
				c.Close(4001, "as you wish")
				return
			case string(d) == "drop":
				c.CloseNow()
				return
			case string(d) == "flood":
				for i := range 5000 {
					_ = c.Write(r.Context(), websocket.MessageText, fmt.Appendf(nil, "%d", i))
				}
			default:
				_ = c.Write(r.Context(), typ, append([]byte("echo "), d...))
			}
		}
	}))
	defer srv.Close()
	open := func(key string) (*Session, error) {
		return b.WebSocket(t.Context(), &engine.Prepared{Method: "GET", URL: "ws" + strings.TrimPrefix(srv.URL, "http"), Headers: []engine.Header{{"X-Key", key}, {"Content-Type", "x"}}}, []string{"v1.sms", "v2.sms"}, false, me)
	}
	if _, err := open("wrong"); err == nil || err.Error() != "The server answered HTTP 401 Unauthorized: who are you?" {
		t.Fatal(err)
	}
	s, err := open("secret")
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range []Message{{Data: `{"a":1}`}, {Data: "AQ ID\n", Binary: true}} {
		if _, err := b.Send("u", s.ID, m); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := b.Send("u", s.ID, Message{Data: "%%", Binary: true}); err == nil {
		t.Error("wrong base64 was accepted")
	}
	b.until(s.ID, "binary echo", func(e Event) bool { return e.Binary && e.Dir == "in" })
	if err := b.Ping("u", s.ID); err != nil {
		t.Fatal(err)
	}
	b.until(s.ID, "pong", func(e Event) bool { return e.Type == "pong" })
	if _, err := b.Get("somebody else", s.ID); err == nil {
		t.Error("another user can read the connection")
	}
	if _, err := b.Send("u", s.ID, Message{Data: "bye"}); err != nil {
		t.Fatal(err)
	}
	l := b.until(s.ID, "close", ended)
	if i := l[0].Info; i == nil || i.Protocol != "v2.sms" || i.Status != 101 || i.HandshakeMs == nil {
		t.Errorf("%+v", l[0].Info)
	}
	got := line(l)
	for _, want := range []string{"open", `message out={"a":1}`, `message in=echo{"a":1}`, "message out=AQID", "message in=ZWNobyABAgM=", "ping out", "pong in", "message out=bye", "close 4001 as you wish"} {
		if !strings.Contains("\n"+got+"\n", "\n"+want+"\n") {
			t.Errorf("no %q in\n%s", want, got)
		}
	}
	if _, err := b.Send("u", s.ID, Message{Data: "x"}); err == nil || err.Error() != "The connection is not open" {
		t.Error(err)
	}

	// what the page gets: in groups, in order, and limited when the server is fast
	s, _ = open("secret")
	_, _ = b.Send("u", s.ID, Message{Data: "flood"})
	b.until(s.ID, "last message", func(e Event) bool { return e.Data == "4999" })
	time.Sleep(3 * batchTime)
	b.mu.Lock()
	n, last, updates := 0, 0, 0
	for _, u := range b.sent {
		if u.ID != s.ID {
			continue
		}
		updates++
		n += len(u.Events) + u.Skipped
		for _, e := range u.Events {
			if e.N <= last {
				t.Fatal("events out of order")
			}
			last = e.N
		}
	}
	b.mu.Unlock()
	if n != 5002 || last != 5002 || updates > 500 {
		t.Errorf("%d events, last %d, in %d updates", n, last, updates)
	}
	if x, _ := b.Get("u", s.ID); len(x.Log) != maxEvents || x.Counts.In != 5000 {
		t.Errorf("%d kept, %+v", len(x.Log), x.Counts)
	}
	_ = b.Close("u", s.ID, 3000, "done")
	eq(t, line(b.until(s.ID, "close", ended)[maxEvents-1:]), "close 3000 done")

	s, _ = open("secret")
	_, _ = b.Send("u", s.ID, Message{Data: "drop"})
	if l := line(b.until(s.ID, "close", ended)); !strings.Contains(l, "close 1006 the connection was lost") {
		t.Error(l)
	}
	if _, err := b.WebSocket(t.Context(), &engine.Prepared{Method: "GET", URL: "ws://127.0.0.1:1/"}, nil, false, me); err == nil || !strings.HasPrefix(err.Error(), "ECONNREFUSED") {
		t.Error(err)
	}
	if n := len(b.List("u")); n != 3 {
		t.Errorf("%d connections in the list", n)
	}
}

func TestEventStream(t *testing.T) {
	b := start(t)
	gone := make(chan bool, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		switch r.URL.Path {
		case "/no":
			http.Error(w, "not here", 404)
			return
		case "/moved":
			http.Redirect(w, r, "/", 302)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "\ufeff: hello\r\ndata: %s %s\r\n\r\nid: 7\nevent: report\ndata: a\ndata:  b\n\nevent: empty\n\ndata: cr\rdata: x\r\r", r.Method, body)
		w.(http.Flusher).Flush()
		if r.URL.Path == "/end" {
			fmt.Fprint(w, "data: unfinished")
			return
		}
		<-r.Context().Done()
		gone <- true
	}))
	defer srv.Close()
	open := func(path string) (*Session, error) {
		return b.EventStream(t.Context(), &engine.Prepared{Method: "POST", URL: srv.URL + path, Body: []byte("body")}, false, false, me)
	}
	want := "open\ncomment in=hello\nmessage in message=POSTbody\nmessage in report#7=ab\nmessage in empty#7\nmessage in message#7=crx\n"
	s, err := open("/end")
	if err != nil {
		t.Fatal(err)
	}
	l := b.until(s.ID, "close", ended)
	eq(t, line(l), want+"close the server ended the stream")
	if l[3].Data != "a\n b" {
		t.Errorf("%q", l[3].Data)
	}
	if s, err = open("/"); err != nil {
		t.Fatal(err)
	}
	b.until(s.ID, "last event", func(e Event) bool { return e.Data == "cr\nx" })
	_ = b.Close("u", s.ID, 0, "")
	eq(t, line(b.until(s.ID, "close", ended)), want+"close closed by you")
	select {
	case <-gone:
	case <-time.After(5 * time.Second):
		t.Error("the connection stayed open")
	}
	if _, err := open("/no"); err == nil || err.Error() != "The server answered HTTP 404 Not Found: not here" {
		t.Error(err)
	}
	if _, err := open("/moved"); err == nil || err.Error() != "The server redirects to /. Use that address" {
		t.Error(err)
	}
}

const smsProto = `syntax = "proto3";
package sms.v1;
import "common/types.proto";
import "google/api/annotations.proto";
import "google/protobuf/timestamp.proto";
import "google/protobuf/wrappers.proto";

service Gateway {
  rpc Send (SendRequest) returns (SendReply) { option (google.api.http) = { post: "/v1/sms" body: "*" }; }
  rpc Reports (SendReply) returns (stream Report);
  rpc Upload (stream SendRequest) returns (SendReply);
  rpc Chat (stream SendRequest) returns (stream Report);
}
message SendRequest {
  string to = 1;
  string text = 2;
  repeated string tags = 3;
  map<string, int64> meta = 4;
  oneof when { google.protobuf.Timestamp at = 5; int32 delay_sec = 6; }
  google.protobuf.StringValue sender = 7;
  optional bool flash = 8;
  bytes udh = 9;
}
message SendReply { string message_id = 1; int64 parts = 2; common.State state = 3; }
message Report { string message_id = 1; common.State state = 2; }
`

const typesProto = `syntax = "proto3";
package common;
enum State { UNKNOWN = 0; ACCEPTED = 1; DELIVERED = 2; }
`

// smsServer is a gRPC server made from the description, without generated code.
func smsServer(t *testing.T, s *spec, opts ...grpc.ServerOption) string {
	t.Helper()
	var svc protoreflect.ServiceDescriptor
	for _, x := range s.services {
		svc = x
	}
	in := func(st grpc.ServerStream, name string) (*dynamicpb.Message, error) {
		m := dynamicpb.NewMessage(svc.Methods().ByName(protoreflect.Name(name)).Input())
		return m, st.RecvMsg(m)
	}
	out := func(st grpc.ServerStream, name, js string) error {
		m, err := s.decode(svc.Methods().ByName(protoreflect.Name(name)).Output(), []byte(js))
		if err != nil {
			return err
		}
		return st.SendMsg(m)
	}
	str := func(m *dynamicpb.Message, f string) string {
		return m.Get(m.Descriptor().Fields().ByName(protoreflect.Name(f))).String()
	}
	srv := grpc.NewServer(opts...)
	desc := &grpc.ServiceDesc{ServiceName: "sms.v1.Gateway", HandlerType: (*any)(nil), Metadata: "sms.proto"}
	add := func(name string, h func(st grpc.ServerStream) error) {
		desc.Streams = append(desc.Streams, grpc.StreamDesc{StreamName: name, ClientStreams: true, ServerStreams: true, Handler: func(_ any, st grpc.ServerStream) error { return h(st) }})
	}
	add("Send", func(st grpc.ServerStream) error {
		m, err := in(st, "Send")
		if err != nil {
			return err
		}
		md, _ := metadata.FromIncomingContext(st.Context())
		if str(m, "to") == "" {
			e, _ := status.New(codes.InvalidArgument, "wrong request").WithDetails(&errdetails.BadRequest{FieldViolations: []*errdetails.BadRequest_FieldViolation{{Field: "to", Description: "is missing"}}})
			return e.Err()
		}
		if str(m, "to") == "slow" {
			<-st.Context().Done()
			return st.Context().Err()
		}
		_ = st.SetHeader(metadata.Pairs("x-auth", strings.Join(md["authorization"], ","), "x-raw-bin", strings.Join(md["raw-bin"], "")))
		st.SetTrailer(metadata.Pairs("cost", "2"))
		return out(st, "Send", `{"messageId":"m-`+str(m, "to")+`","parts":"9007199254740993","state":"ACCEPTED"}`)
	})
	add("Reports", func(st grpc.ServerStream) error {
		if _, err := in(st, "Reports"); err != nil {
			return err
		}
		for _, x := range []string{"ACCEPTED", "DELIVERED"} {
			if err := out(st, "Reports", `{"messageId":"m","state":"`+x+`"}`); err != nil {
				return err
			}
		}
		return nil
	})
	add("Upload", func(st grpc.ServerStream) error {
		n := 0
		for {
			if _, err := in(st, "Upload"); err == io.EOF {
				return out(st, "Upload", fmt.Sprintf(`{"parts":%d}`, n))
			} else if err != nil {
				return err
			}
			n++
		}
	})
	add("Chat", func(st grpc.ServerStream) error {
		for {
			m, err := in(st, "Chat")
			switch {
			case err == io.EOF:
				return nil
			case err != nil:
				return err
			case str(m, "text") == "fail":
				return status.Error(codes.ResourceExhausted, "too many")
			}
			if err := out(st, "Chat", `{"messageId":"`+str(m, "to")+`"}`); err != nil {
				return err
			}
		}
	})
	srv.RegisterService(desc, nil)
	r := reflection.NewServerV1(reflection.ServerOptions{Services: srv, DescriptorResolver: s.files})
	reflectionpb.RegisterServerReflectionServer(srv, r)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(srv.Stop)
	return ln.Addr().String()
}

func TestGRPC(t *testing.T) {
	b := start(t)
	protos := []Proto{{Name: "sms.proto", Text: smsProto}, {Name: "types.proto", Text: typesProto}}
	s, err := compile(t.Context(), protos)
	if err != nil {
		t.Fatal(err)
	}
	addr := smsServer(t, s)
	for _, source := range []string{"proto", "reflection"} {
		base := Call{Target: "grpc://" + addr, ProtoSource: source, Protos: protos, Service: "sms.v1.Gateway", Metadata: []engine.Header{{"Authorization", "Bearer x"}, {"raw-bin", "AQI="}, {"Content-Type", "x"}}}
		call := func(method, message string) *Call { c := base; c.Method, c.Message = method, message; return &c }
		svc, err := b.Describe(t.Context(), &base)
		if err != nil {
			t.Fatal(source, err)
		}
		if len(svc) != 1 || svc[0].Name != "sms.v1.Gateway" || len(svc[0].Methods) != 4 || !svc[0].Methods[3].ClientStreaming || svc[0].Methods[1].ClientStreaming {
			t.Fatalf("%s %+v", source, svc)
		}
		tpl, _ := json.Marshal(svc[0].Methods[0].Template)
		eq(t, string(tpl), `{"to":"","text":"","tags":[""],"meta":{"key":"0"},"at":"2026-01-01T00:00:00Z","sender":"","flash":false,"udh":""}`)
		if _, _, err := b.Invoke(t.Context(), call("Send", string(tpl)), me); err != nil {
			t.Error("the template is not a valid message:", err)
		}

		r, _, err := b.Invoke(t.Context(), call("Send", `{"to":"49151","text":"hi"}`), me)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, fmt.Sprintf("%s %s %s %s %s %v", r.Status, r.Messages, r.Headers["x-auth"], r.Headers["x-raw-bin"], r.Trailers["cost"], r.Metadata),
			`OK [{"messageId":"m-49151","parts":"9007199254740993","state":"ACCEPTED"}] Bearer x AQI= 2 [[authorization Bearer x] [raw-bin AQI=]]`)

		r, _, _ = b.Invoke(t.Context(), call("Send", ``), me)
		eq(t, fmt.Sprintf("%d %s %s %s", r.Code, r.Status, r.Message, r.Details), `3 INVALID_ARGUMENT wrong request [{"@type":"type.googleapis.com/google.rpc.BadRequest","fieldViolations":[{"field":"to","description":"is missing","reason":"","localizedMessage":null}]}]`)

		slow := call("Send", `{"to":"slow"}`)
		slow.Timeout = 50 * time.Millisecond
		if r, _, _ = b.Invoke(t.Context(), slow, me); r.Status != "DEADLINE_EXCEEDED" {
			t.Errorf("%+v", r)
		}
		if _, _, err = b.Invoke(t.Context(), call("Send", `{"too":1}`), me); err == nil || !strings.Contains(err.Error(), `does not fit sms.v1.SendRequest`) || !strings.Contains(err.Error(), `unknown field "too"`) {
			t.Error(err)
		}
		if _, _, err = b.Invoke(t.Context(), call("Nope", ``), me); err == nil || err.Error() != `sms.v1.Gateway has no method "Nope". It has: Send, Reports, Upload, Chat` {
			t.Error(err)
		}

		r, _, _ = b.Invoke(t.Context(), call("Reports", `{}`), me) // collected
		eq(t, fmt.Sprintf("%s %s", r.Status, r.Messages), `OK [{"messageId":"m","state":"ACCEPTED"} {"messageId":"m","state":"DELIVERED"}]`)
		lv := call("Reports", `{}`)
		lv.Live = true
		_, x, err := b.Invoke(t.Context(), lv, me)
		if err != nil {
			t.Fatal(err)
		}
		eq(t, line(b.until(x.ID, "end", ended)), "open\nmessage out={\"messageId\":\"\",\"parts\":\"0\",\"state\":\"UNKNOWN\"}\nhalf-close out\nheaders\nmessage in={\"messageId\":\"m\",\"state\":\"ACCEPTED\"}\nmessage in={\"messageId\":\"m\",\"state\":\"DELIVERED\"}\nclose 0")

		_, x, err = b.Invoke(t.Context(), call("Upload", `{"to":"1"}`), me)
		if err != nil {
			t.Fatal(err)
		}
		for _, m := range []string{`{"to":"2"}`, `"{\"to\":\"3\"}"`} {
			if _, err := b.Send("u", x.ID, Message{JSON: json.RawMessage(m)}); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := b.Send("u", x.ID, Message{JSON: json.RawMessage(`{"to":5}`)}); err == nil {
			t.Error("a wrong message was sent")
		}
		if err := b.End("u", x.ID); err != nil {
			t.Fatal(err)
		}
		if l := line(b.until(x.ID, "end", ended)); !strings.Contains(l, `message in={"messageId":"","parts":"3","state":"UNKNOWN"}`) {
			t.Error(l)
		}

		_, x, _ = b.Invoke(t.Context(), call("Chat", `{"to":"a"}`), me)
		b.until(x.ID, "answer", func(e Event) bool { return e.Dir == "in" && e.Type == "message" })
		_, _ = b.Send("u", x.ID, Message{JSON: json.RawMessage(`{"text":"fail"}`)})
		if l := line(b.until(x.ID, "end", ended)); !strings.HasSuffix(l, "error 8 too many") {
			t.Error(l)
		}
		_, x, _ = b.Invoke(t.Context(), call("Chat", `{"to":"a"}`), me)
		_ = b.Close("u", x.ID, 0, "")
		if l := line(b.until(x.ID, "end", ended)); !strings.HasSuffix(l, "error 1 cancelled by you") {
			t.Error(l)
		}
	}
	for _, x := range []struct {
		c    Call
		want string
	}{
		{Call{Target: "127.0.0.1:1", ProtoSource: "reflection"}, "connection refused"},
		{Call{Target: addr, TLS: true, ProtoSource: "reflection"}, "the server does not use TLS"},
		{Call{Target: "{{grpcHost}}"}, "Unresolved variable"},
		{Call{ProtoSource: "proto", Protos: []Proto{{"a.proto", "syntax = \"proto3\";\nimport \"x/y.proto\";"}}}, `"x/y.proto" is missing`},
		{Call{ProtoSource: "proto", Protos: []Proto{{"a.proto", "syntax = \"proto3\";\nmessage {"}}}, "a.proto:2:9"},
		{Call{ProtoSource: "proto"}, "Add a .proto file"},
	} {
		if _, err := b.Describe(t.Context(), &x.c); err == nil || !strings.Contains(err.Error(), x.want) {
			t.Errorf("%q, expected %q", err, x.want)
		}
	}
}

func TestGRPCOverTLS(t *testing.T) {
	b := start(t)
	s, err := compile(t.Context(), []Proto{{"sms.proto", smsProto}, {"common/types.proto", typesProto}})
	if err != nil {
		t.Fatal(err)
	}
	x := httptest.NewUnstartedServer(nil)
	x.EnableHTTP2 = true
	x.StartTLS()
	cert := x.TLS.Certificates[0]
	x.Close()
	addr := smsServer(t, s, grpc.Creds(credentials.NewServerTLSFromCert(&cert)))
	c := Call{Target: addr, TLS: true, ProtoSource: "reflection", Service: "sms.v1.Gateway", Method: "Send", Message: `{"to":"1"}`}
	if _, _, err := b.Invoke(t.Context(), &c, me); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Error(err)
	}
	c.Insecure = true
	if r, _, err := b.Invoke(t.Context(), &c, me); err != nil || r.Status != "OK" {
		t.Error(r, err)
	}
	c.TLS = false
	if _, _, err := b.Invoke(t.Context(), &c, me); err == nil || !strings.Contains(err.Error(), "turn on TLS") {
		t.Error(err)
	}
	if proto.Size(dynamicpb.NewMessage(s.services[0].Methods().Get(0).Input())) != 0 {
		t.Error("an empty message has a size")
	}
}

func TestTarget(t *testing.T) {
	for _, x := range [][2]string{{"localhost:50051", "localhost:50051"}, {"grpcs://api.example.com/", "api.example.com:443"}, {"::1", "[::1]:443"}, {"[::1]:9", "[::1]:9"}, {" h ", "h:443"}} {
		if got, err := Target(x[0], true); err != nil || got != x[1] {
			t.Error(x, got, err)
		}
	}
	if _, err := Target("host:1/path", true); err == nil {
		t.Error("a path was accepted")
	}
}
