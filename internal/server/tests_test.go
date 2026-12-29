package server

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"apistorm/internal/ojson"
)

func smsHost(t *testing.T, segments int) string {
	n := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n++
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Set-Cookie", "sid=hidden-cookie")
		if r.URL.Path == "/slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(5 * time.Second):
			}
		}
		fmt.Fprintf(w, `{"id":"m%d","segments":%d,"key":%q,"got":%q}`, n, segments, r.Header.Get("X-Api-Key"), b)
	}))
	t.Cleanup(s.Close)
	return s.URL
}

func (c *tc) finished(id string) any {
	c.t.Helper()
	for range 500 {
		if r := c.do(200, "GET", "/api/tests/"+id, nil); at(r, "status") != "running" {
			return r
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.t.Fatal("the test does not end")
	return nil
}

func setup(t *testing.T) (c *tc, col, targets any, ids []any) {
	c = start(t, Config{User: "boss", Password: "correct horse"})
	c.hdr["Authorization"] = "Basic Ym9zczpjb3JyZWN0IGhvcnNl"
	col = c.do(200, "POST", "/api/collections", `{"name":"SMS","requests":[{"name":"Send","method":"POST","url":"{{baseUrl}}/sms?token=url-secret","headers":[{"key":"X-Api-Key","value":"{{apiKey}}"}],"body":{"mode":"json","raw":"{\"ref\":\"{{$uuid}}\",\"password\":\"body-secret\"}"},"compare":{"rules":{"typeOnly":["id"]}}},{"name":"List","url":"{{baseUrl}}/list"}]}`)
	for i, x := range []struct {
		name string
		prod bool
	}{{"QA", false}, {"Live", true}} {
		env := c.do(200, "POST", "/api/environments", ojson.Of("name", x.name, "variables", []any{ojson.Of("key", "baseUrl", "value", smsHost(t, i+1)), ojson.Of("key", "apiKey", "value", "topsecret-"+x.name, "secret", true)}))
		ids = append(ids, at(c.do(200, "POST", "/api/targets", ojson.Of("name", x.name, "group", "EU", "environmentId", at(env, "id"), "production", x.prod)), "id"))
	}
	return c, col, c.do(200, "GET", "/api/targets", nil), ids
}

func TestCompareAcrossTargets(t *testing.T) {
	c, col, _, ids := setup(t)
	run := ojson.Of("collectionId", at(col, "id"), "targetIds", ids, "compare", "baseline")
	ask := c.do(409, "POST", "/api/tests/run", run)
	c.eq("production needs a confirmation", fmt.Sprint(at(ask, "confirm[0].name"), at(ask, "requests"), at(ask, "changing")), "Live21")
	run.Set("confirmed", []any{ids[1]})
	r := c.finished(at(c.do(200, "POST", "/api/tests/run", run), "id").(string))
	c.eq("status", at(r, "status"), "failed")
	c.eq("difference", ojson.Compact(at(r, "steps[0].cells[1].diff.differences[0]")), `{"path":"$.segments","kind":"value","want":1,"got":2}`)
	c.eq("own credentials", at(r, "steps[0].cells[1].sent.headers.length") != nil && strings.Contains(at(r, "steps[0].cells[1].body").(string), "topsecret-Live"), true)
	id := at(r, "id").(string)
	list := c.do(200, "GET", "/api/tests", nil)
	c.eq("list", fmt.Sprint(at(list, "tests[0].targets[1].failed"), at(list, "tests[0].steps.length"), at(list, "active.length")), "200")

	// nothing that leaves the server contains a credential
	bug := at(c.do(200, "GET", "/api/tests/"+id+"/bug?step=1&target=1", nil), "markdown").(string)
	if !strings.Contains(bug, "$.segments: expected 1, got 2") || !strings.Contains(bug, "-X POST") || !strings.Contains(bug, "Response of QA") {
		t.Error(bug)
	}
	c.do(200, "POST", "/api/users", `{"name":"qa","role":"viewer","password":"viewer pass"}`)
	texts := map[string]string{"bug": bug}
	for _, f := range []string{"html", "junit", "json"} {
		_, texts[f] = c.raw("GET", "/api/tests/"+id+"/export?format="+f, "")
	}
	qa := c.with("Authorization", "x")
	qa.hdr["Authorization"] = "Basic cWE6dmlld2VyIHBhc3M="
	_, texts["viewer"] = qa.raw("GET", "/api/tests/"+id, "")
	_, texts["targets"] = qa.raw("GET", "/api/targets", "")
	for k, x := range texts {
		for _, secret := range []string{"topsecret", "url-secret", "body-secret", "hidden-cookie"} {
			if strings.Contains(x, secret) {
				t.Errorf("%s shows %s", k, secret)
			}
		}
		if len(x) < 100 {
			t.Errorf("%s: %s", k, x)
		}
	}
	qa.do(403, "POST", "/api/tests/run", run)
}

func TestHiderReachesNestedJSON(t *testing.T) {
	for _, in := range []string{
		`{"password":"abc-hid"}`, `{"password":"a\"b-hid"}`, `{"got":"{\"password\":\"b-hid\",\"x\":1}"}`, `{"got":"{\"password\":\"a\\\"b-hid\",\"x\":1}"}`,
		`{"got":"{\"password\": \"a\\\\b\\nc-hid\"}"}`, `https://a/?api_key=b-hid&x=1`,
	} {
		out := hider{}.text(in)
		if strings.Contains(out, "hid") || !strings.Contains(out, masked) {
			t.Errorf("%s\n%s", in, out)
		}
		if in[0] == '{' {
			if _, err := ojson.Parse([]byte(out)); err != nil {
				t.Errorf("no longer JSON: %s", out)
			}
		}
	}
}

func TestRowsKeepOrderAndDigits(t *testing.T) {
	c := start(t, Config{})
	v := c.do(200, "POST", "/api/suites", `{"name":"x","rows":[{"to":"1","text":"a","n":12345678901234567890}]}`)
	c.eq("rows", ojson.Compact(at(c.do(200, "GET", "/api/suites", nil), "[0].rows")), `[{"to":"1","text":"a","n":12345678901234567890}]`)
	c.eq("returned", ojson.Compact(at(v, "rows")), `[{"to":"1","text":"a","n":12345678901234567890}]`)
	c.do(400, "POST", "/api/suites", `{"name":"x","rows":[null]}`)
	m := rowMaps([]*ojson.Object{ojson.Of("n", json.Number("12345678901234567890"), "i", json.Number("7"), "f", json.Number("0.5"))})[0]
	c.eq("values", fmt.Sprintf("%T %T %T", m["n"], m["i"], m["f"]), "string float64 float64")
}

func TestSuiteGoldenContractAndBackup(t *testing.T) {
	c, col, _, ids := setup(t)
	cid := at(col, "id").(string)
	first := at(col, "requests[0].id")
	suite := c.do(200, "POST", "/api/suites", ojson.Of("name", "Nightly", "collectionId", cid, "targetIds", []any{ids[0]}, "requests", []any{first}, "rows", []any{ojson.Of("n", 1), ojson.Of("n", 2)}))
	sid := at(suite, "id").(string)
	c.do(400, "POST", "/api/suites", `{"name":"x","rules":{"mask":["("]}}`)
	c.do(400, "POST", "/api/targets", `{"name":"x","url":"ftp://a"}`)
	c.do(400, "POST", "/api/targets", `{"name":"x"}`)
	r := c.finished(at(c.do(200, "POST", "/api/tests/run", ojson.Of("suiteId", sid)), "id").(string))
	c.eq("rows", fmt.Sprint(at(r, "status"), at(r, "steps.length")), "passed2")

	golden := with(suite, "compare", "golden")
	golden = with(c.do(200, "PUT", "/api/suites/"+sid, golden))
	c.do(409, "PUT", "/api/suites/"+sid, suite)
	c.do(400, "POST", "/api/tests/run", ojson.Of("suiteId", sid)) // nothing saved yet
	c.eq("saved", at(c.do(200, "POST", "/api/golden", ojson.Of("testId", at(r, "id"), "target", 0)), "saved"), 2)
	r = c.finished(at(c.do(200, "POST", "/api/tests/run", ojson.Of("suiteId", sid)), "id").(string))
	// the reference is random, so the echoed body differs from the saved reply, the message id may
	c.eq("compared with the saved reply", ojson.Compact(at(r, "steps[0].cells[0].diff.count")), "1")
	c.do(200, "PUT", "/api/suites/"+sid, with(golden, "rules", ojson.Of("typeOnly", []any{"got"})))
	r = c.finished(at(c.do(200, "POST", "/api/tests/run", ojson.Of("suiteId", sid)), "id").(string))
	c.eq("rules of suite and request", at(r, "status"), "passed")

	c.do(400, "POST", "/api/tests/run", ojson.Of("collectionId", cid, "contract", true))
	c.do(400, "PUT", "/api/collections/"+cid+"/spec", `{"text":"a: 1"}`)
	c.do(200, "PUT", "/api/collections/"+cid+"/spec", ojson.Of("text", `{"openapi":"3.0.0","paths":{"/sms":{"post":{"responses":{"200":{"content":{"application/json":{"schema":{"type":"object","properties":{"segments":{"type":"string"}}}}}}}}},"/list":{"get":{"responses":{"200":{}}}}}}`))
	r = c.finished(at(c.do(200, "POST", "/api/tests/run", ojson.Of("collectionId", cid, "contract", true, "targetIds", []any{ids[0]}, "requests", []any{first})), "id").(string))
	c.eq("contract", fmt.Sprint(at(r, "steps[0].cells[0].contract[0]"), at(r, "coverage.covered"), at(r, "coverage.total")), "$.segments is integer, expected string12")

	// a backup keeps the links between suites, targets, requests and saved replies, restored or merged
	_, backup := c.raw("GET", "/api/export/workspace", "")
	for _, mode := range []string{"replace", "merge"} {
		d := start(t, Config{})
		d.do(200, "POST", "/api/import", ojson.Of("text", backup, "mode", mode))
		s2 := d.do(200, "GET", "/api/suites", nil)
		c.eq(mode+" keeps the id", at(s2, "[0].id") == sid, mode == "replace")
		r := d.finished(at(d.do(200, "POST", "/api/tests/run", ojson.Of("suiteId", at(s2, "[0].id"))), "id").(string))
		c.eq(mode, at(r, "status"), "passed")
		c.eq(mode+" spec", at(d.do(200, "GET", "/api/collections/"+at(s2, "[0].collectionId").(string)+"/spec", nil), "spec.total"), 2)
	}
}

func TestStopAndRunFromTab(t *testing.T) {
	c := start(t, Config{})
	u := smsHost(t, 1)
	id := at(c.do(200, "POST", "/api/tests/run", ojson.Of("request", ojson.Of("name", "tab", "url", u+"/slow"))), "id").(string)
	c.eq("running", at(c.do(200, "GET", "/api/tests", nil), "active.length"), 1)
	c.do(409, "DELETE", "/api/tests/"+id, nil)
	c.do(200, "POST", "/api/tests/"+id+"/stop", nil)
	c.eq("stopped", at(c.finished(id), "status"), "stopped")
	c.do(200, "POST", "/api/tests/"+id+"/keep", `{"keep":true}`)
	c.eq("kept", at(c.do(200, "DELETE", "/api/tests", nil), "deleted"), 0)
	c.do(200, "DELETE", "/api/tests/"+id, nil)
	c.do(404, "GET", "/api/tests/"+id, nil)
	// a running test does not block closing the server
	c.do(200, "POST", "/api/tests/run", ojson.Of("request", ojson.Of("url", u+"/slow")))
	began := time.Now()
	c.s.Close()
	c.s.stop = nil
	if time.Since(began) > 3*time.Second {
		t.Error("closing took", time.Since(began))
	}
}
