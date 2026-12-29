package suite

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"apistorm/internal/diff"
	"apistorm/internal/model"
)

// host imitates one version of the SMS application.
func host(t *testing.T, segments, extra string) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/login":
			fmt.Fprintf(w, `{"token":"t-%s"}`, r.Header.Get("X-Key"))
		case "/send":
			n.Add(1)
			fmt.Fprintf(w, `{"auth":%q,"echo":%s,"segments":%s,"messageId":"m%d"%s}`, strings.Split(r.Header.Get("Authorization"), "-")[0], b, segments, n.Load(), extra)
		case "/list":
			fmt.Fprintf(w, `{"at":%d,"items":[1,2]}`, n.Add(1))
		default:
			w.WriteHeader(404)
			fmt.Fprint(w, `{}`)
		}
	}))
	t.Cleanup(s.Close)
	return s, &n
}

func req(id, method, url, body, more string) *model.Request {
	r := &model.Request{}
	if err := model.Decode([]byte(fmt.Sprintf(`{"id":%q,"name":%q,"method":%q,"url":%q,"body":{"mode":%q,"raw":%q}%s}`, id, id, method, url, map[bool]string{true: "json", false: "none"}[body != ""], body, more)), r); err != nil {
		panic(err)
	}
	return r.Normalize()
}

func plan(t *testing.T) (Plan, *atomic.Int32) {
	old, calls := host(t, "1", "")
	next, _ := host(t, "2", `,"new":true`)
	return Plan{Name: "Compare", Baseline: 0, Noise: "safe",
		Targets: []*Target{{ID: "a", Name: "v1", URL: old.URL, Variables: []model.KV{model.Pair("key", "k1")}}, {ID: "b", Name: "v2", URL: next.URL, Variables: []model.KV{model.Pair("key", "k2")}}},
		Cases: []Case{
			{Phase: "setup", Request: req("login", "POST", "{{baseUrl}}/login", "", `,"headers":[{"key":"X-Key","value":"{{key}}"}],"extract":[{"var":"tok","from":"json","path":"token"}]`)},
			{Request: req("send", "POST", "{{baseUrl}}/send", `{"to":"{{$randomDigits(10)}}","id":"{{$uuid}}"}`, `,"auth":{"type":"bearer","token":"{{tok}}"}`), Rules: diff.Rules{TypeOnly: []string{"messageId"}}},
			{Request: req("list", "GET", "https://prod.example/list", "", "")},
			{Phase: "cleanup", Request: req("clean", "DELETE", "{{baseUrl}}/gone", "", `,"assertions":[{"type":"status","value":"404"}]`)},
		}}, calls
}

func TestCompareHosts(t *testing.T) {
	p, calls := plan(t)
	r := Run(context.Background(), p)
	if r.Status != "failed" || len(r.Steps) != 4 || r.Total != 4 {
		t.Fatalf("%s %d", r.Status, len(r.Steps))
	}
	send := r.Steps[1]
	if send.Cells[0].Verdict != Pass || send.Cells[1].Verdict != Fail {
		t.Errorf("%+v", send.Cells[1])
	}
	// the generated number and id are the same for both hosts, so only the real differences remain
	if why := fmt.Sprint(send.Cells[1].Reasons()); why != "[$.segments: expected 1, got 2 $.new was not expected: true]" {
		t.Error(why)
	}
	if !strings.Contains(send.Cells[1].Body, `"auth":"Bearer t"`) || !strings.Contains(send.Cells[1].Sent.URL, p.Targets[1].URL) {
		t.Error("every target logs in for itself")
	}
	for i, k := range []string{"k1", "k2"} {
		if r.Steps[0].Cells[i].Extracted["tok"] != "t-"+k {
			t.Error("separate credentials", r.Steps[0].Cells[i].Extracted)
		}
	}
	list := r.Steps[2]
	if list.Cells[1].Verdict != Pass || list.Noise == nil || list.Noise.TypeOnly[0] != "$.at" {
		t.Errorf("noise: %+v %v", list.Noise, list.Cells[1].Reasons())
	}
	// one send plus the list called twice: a message is never sent twice to find noise
	if calls.Load() != 3 {
		t.Errorf("%d calls to the baseline", calls.Load())
	}
	if r.Steps[3].Cells[0].Verdict != Pass || r.Targets[1].Failed != 1 {
		t.Error("cleanup")
	}

	x, err := r.JUnit()
	var back junitSuites
	if err != nil || xml.Unmarshal(x, &back) != nil || back.Tests != 8 || back.Failures != 1 || back.Suites[1].Cases[1].Failure == nil {
		t.Errorf("%v %s", err, x)
	}
	h, err := r.HTML()
	if err != nil || !strings.Contains(h, "$.segments: expected 1, got 2") || strings.Contains(h, "Bearer t-k1") {
		t.Error("report", err)
	}
}

func TestDataRowsStopAndGolden(t *testing.T) {
	p, _ := plan(t)
	p.Targets, p.Baseline = p.Targets[:1], -1
	p.Cases = []Case{{Request: req("send", "POST", "{{baseUrl}}/send", `{"to":"{{to}}"}`, `,"assertions":[{"type":"jsonPath","path":"$.echo.to","op":"eq","value":"{{x}}"},{"type":"jsonPath","path":"$.echo.to","op":"neq","value":"2"}]`)}}
	p.Cases[0].Request.Assertions = p.Cases[0].Request.Assertions[1:]
	p.Rows = []map[string]any{{"to": "1"}, {"to": 2}, {"to": "3"}}
	r := Run(context.Background(), p)
	if len(r.Steps) != 3 || r.Targets[0].Passed != 2 || r.Steps[1].Cells[0].Verdict != Fail || r.Steps[2].Label() != "send [row 3]" {
		t.Fatalf("%+v", r.Targets[0])
	}
	golden := map[string]diff.Reply{}
	for _, s := range r.Steps {
		x, _ := s.Cells[0].Reply()
		golden[GoldenKey(s.RequestID, s.Row)] = x
	}
	p.StopFail = true
	if r := Run(context.Background(), p); len(r.Steps) != 2 || r.Status != "failed" {
		t.Error("stop at the first failure")
	}
	p.StopFail, p.Golden = false, golden
	p.Cases[0].Request.Assertions = nil
	if r := Run(context.Background(), p); r.Targets[0].Failed != 3 { // the message id differs
		t.Errorf("%+v", r.Targets[0])
	}
	p.Cases[0].Rules.TypeOnly = []string{"messageId"}
	if r := Run(context.Background(), p); r.Status != "passed" {
		t.Error(r.Steps[0].Cells[0].Reasons())
	}
	delete(golden, GoldenKey("send", 2))
	if r := Run(context.Background(), p); r.Targets[0].Failed != 1 {
		t.Error("a missing golden reply must not pass")
	}
}

func TestSetupFailureStopsTestsAndCleanupAlwaysRuns(t *testing.T) {
	p, _ := plan(t)
	p.Cases[0].Request.URL = "{{baseUrl}}/nothing"
	r := Run(context.Background(), p)
	if len(r.Steps) != 2 || r.Steps[1].Phase != "cleanup" || r.Status != "failed" {
		t.Errorf("%d steps, %s", len(r.Steps), r.Status)
	}
	p, _ = plan(t)
	ctx, cancel := context.WithCancel(context.Background())
	p.OnStep = func(s *Step) { cancel() }
	if r = Run(ctx, p); r.Status != "stopped" || len(r.Steps) != 2 || r.Steps[1].Cells[0].Verdict != Pass {
		t.Errorf("%s %d", r.Status, len(r.Steps))
	}
}

func TestTargetAddress(t *testing.T) {
	for in, want := range map[string]string{"{{baseUrl}}/a?b=1": "http://t/v2/a?b=1", "https://old:8080/a": "http://t/v2/a", "https://{{host}}/a": "http://t/v2/a", "{{baseUrl}}": "http://t/v2", "old.example/a": "http://t/v2/a"} {
		if got := (&Target{URL: "http://t/v2/"}).apply(&model.Request{URL: in}, nil).URL; got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
}
