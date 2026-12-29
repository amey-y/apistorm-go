package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"apistorm/internal/ojson"
)

// The API forgets one rule of its description: the longest text. Exactly that must be found.
func TestNegative(t *testing.T) {
	c := start(t, Config{Port: 0, CBPort: freePort(t)})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		var m struct {
			To   *string `json:"to"`
			Text *string `json:"text"`
		}
		switch {
		case r.Method != "POST":
			w.WriteHeader(405)
		case r.Header.Get("Authorization") != "Bearer good":
			w.WriteHeader(401)
		case json.Unmarshal(b, &m) != nil || m.To == nil || m.Text == nil || *m.Text == "" || !strings.HasPrefix(*m.To, "+") || r.Header.Get("Content-Type") != "application/json":
			w.WriteHeader(400)
		default:
			w.WriteHeader(202)
		}
	}))
	defer up.Close()
	col := c.do(200, "POST", "/api/collections", ojson.Of("name", "SMS", "auth", ojson.Of("type", "bearer", "token", "{{token}}"), "variables", []any{ojson.Of("key", "baseUrl", "value", up.URL+"/v1"), ojson.Of("key", "token", "value", "good")},
		"scripts", ojson.Of("post", "pm.test('accepted', () => pm.response.to.have.status(202))"),
		"requests", []any{ojson.Of("name", "Send", "method", "POST", "url", "{{baseUrl}}/messages", "body", ojson.Of("mode", "json", "raw", `{"to":"+4915123","text":"hi"}`)), ojson.Of("name", "Socket", "protocol", "ws", "url", "ws://x")}))
	id := ojson.String(at(col, "id"))
	out := c.do(200, "POST", "/api/tests/negative", ojson.Of("collectionId", id))
	c.eq("described", at(out, "described"), 0)
	c.eq("description", at(out, "hasDescription"), false)

	c.do(200, "PUT", "/api/collections/"+id+"/spec", ojson.Of("text", `{"openapi":"3.0.0","info":{"title":"x"},"servers":[{"url":"/v1"}],"paths":{"/messages":{"post":{"requestBody":{"required":true,"content":{"application/json":{"schema":{
		"type":"object","required":["to","text"],"properties":{"to":{"type":"string","pattern":"^\\+\\d+$"},"text":{"type":"string","minLength":1,"maxLength":160}}}}}},"responses":{"202":{"description":"ok"}}}}}}`))
	out = c.do(200, "POST", "/api/tests/negative", ojson.Of("collectionId", id))
	c.eq("described", at(out, "described"), 1)
	cases := at(out, "cases").([]any)
	if len(cases) < 20 || len(cases) != len(at(out, "collection.requests").([]any)) {
		t.Fatal(ojson.Pretty(out))
	}
	c.eq("number of saved collections", len(at(c.do(200, "GET", "/api/workspace", nil), "collections").([]any)), 2)
	run := c.do(200, "POST", "/api/tests/run", ojson.Of("collection", at(out, "collection"), "name", "Negative", "noise", "off"))
	res := c.finished(ojson.String(at(run, "id")))
	var failed []string
	for _, s := range at(res, "steps").([]any) {
		if at(s, "cells[0].verdict") != "pass" {
			failed = append(failed, ojson.String(at(s, "name"))+" "+ojson.String(at(s, "cells[0].status")))
		}
	}
	c.eq("accepted by mistake", strings.Join(failed, "; "), "text: 161 characters, the maximum is 160 202")
	c.do(400, "POST", "/api/tests/negative", ojson.Of("request", ojson.Of("protocol", "ws", "url", "ws://x")))
}
