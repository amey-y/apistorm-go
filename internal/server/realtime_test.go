package server

import (
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

func TestRealtime(t *testing.T) {
	c := start(t, Config{Port: 0, CBPort: freePort(t)})
	ev := c.listen()
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/events" {
			w.Header().Set("Content-Type", "text/event-stream")
			_, _ = w.Write([]byte("data: " + r.Header.Get("X-Sign") + " " + r.URL.Query().Get("q") + "\n\n"))
			return
		}
		x, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		_ = x.Write(r.Context(), websocket.MessageText, []byte("hello "+r.Header.Get("Authorization")+" "+r.URL.RawQuery))
		for {
			typ, b, err := x.Read(r.Context())
			if err != nil {
				return
			}
			_ = x.Write(r.Context(), typ, b)
		}
	}))
	defer up.Close()
	host := strings.TrimPrefix(up.URL, "http://")
	env := c.do(200, "POST", "/api/environments", ojson.Of("name", "QA", "variables", []model.KV{model.Pair("host", host), model.Pair("token", "t-1"), model.Pair("name", "Asha")}))
	envID := at(env, "id")

	req := func(kv ...any) any {
		return ojson.Of("environmentId", envID, "clientId", "tab1", "request", ojson.Of(kv...))
	}
	id := at(c.do(200, "POST", "/api/realtime/connect", req("name", "Socket", "protocol", "ws", "url", "ws://{{host}}/chat", "params", []model.KV{model.Pair("room", "{{name}}")},
		"auth", ojson.Of("type", "bearer", "token", "{{token}}"))), "id").(string)
	c.do(200, "POST", "/api/sessions/"+id+"/send", ojson.Of("data", "hi {{name}}", "interpolate", true, "environmentId", envID))
	c.do(200, "POST", "/api/sessions/"+id+"/send", ojson.Of("data", "raw {{name}}"))
	c.until("three messages", func() bool { return ojson.String(at(c.do(200, "GET", "/api/sessions/"+id, nil), "counts.in")) == "3" })
	var in []string
	for _, e := range at(c.do(200, "GET", "/api/sessions/"+id, nil), "log").([]any) {
		if at(e, "dir") == "in" {
			in = append(in, at(e, "data").(string))
		}
	}
	c.eq("value", strings.Join(in, "|"), "hello Bearer t-1 room=Asha|hi Asha|raw {{name}}")
	first := ev.wait(t, "session")
	c.eq("value", at(first, "id"), id)
	c.eq("value", at(first, "clientId"), "tab1")
	c.do(400, "POST", "/api/sessions/"+id+"/close", ojson.Of("code", 1002))
	c.do(200, "POST", "/api/sessions/"+id+"/close", nil)
	c.until("closed", func() bool { return at(c.do(200, "GET", "/api/sessions/"+id, nil), "state") == "closed" })
	c.eq("value", len(c.do(200, "GET", "/api/sessions", nil).([]any)), 1)

	// a script computes a header, the event stream arrives
	id = at(c.do(200, "POST", "/api/realtime/connect", req("name", "Events", "protocol", "sse", "url", "{{host}}/events", "params", []model.KV{model.Pair("q", "1")},
		"scripts", ojson.Of("pre", "pm.request.headers.upsert({key:'X-Sign', value: pm.environment.get('token') + '!'})"))), "id").(string)
	c.until("ended", func() bool { return at(c.do(200, "GET", "/api/sessions/"+id, nil), "state") == "closed" })
	c.eq("value", at(c.do(200, "GET", "/api/sessions/"+id, nil), "log[1].data"), "t-1! 1")

	c.do(400, "POST", "/api/realtime/connect", req("protocol", "http", "url", "http://{{host}}"))
	c.do(400, "POST", "/api/realtime/connect", req("protocol", "ws", "url", "ws://{{nowhere}}/"))

	// gRPC: headers and auth become metadata
	srv := grpc.NewServer(grpc.UnknownServiceHandler(func(_ any, st grpc.ServerStream) error {
		md, _ := metadata.FromIncomingContext(st.Context())
		return status.Error(5, strings.Join(append(md["authorization"], md["x-team"]...), " "))
	}))
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Stop()
	g := ojson.Of("target", ln.Addr().String(), "tls", false, "protoSource", "proto", "service", "x.S", "method", "M", "message", `{}`,
		"protos", []any{ojson.Of("name", "x.proto", "text", `syntax="proto3"; package x; import "google/protobuf/empty.proto"; service S { rpc M(google.protobuf.Empty) returns (google.protobuf.Empty); }`)})
	body := req("name", "Call", "protocol", "grpc", "url", "", "headers", []model.KV{model.Pair("X-Team", "{{name}}")}, "auth", ojson.Of("type", "bearer", "token", "{{token}}"), "grpc", g)
	c.eq("value", at(c.do(200, "POST", "/api/grpc/describe", body), "services[0].methods[0].name"), "M")
	r := c.do(200, "POST", "/api/grpc/invoke", body)
	c.eq("value", at(r, "status"), "NOT_FOUND")
	c.eq("value", at(r, "message"), "Bearer t-1 Asha")
}
