package contract

import (
	"fmt"
	"strings"
	"testing"

	"apistorm/internal/convert"
)

const spec = `openapi: 3.0.0
info: {title: SMS, version: "1"}
servers: [{url: "https://prod.example/api/v2"}]
paths:
  /messages:
    post:
      responses:
        "202": {description: ok, content: {application/json: {schema: {$ref: "#/components/schemas/Message"}}}}
        4XX: {description: bad, content: {application/json: {schema: {type: object, required: [error]}}}}
  /messages/{id}:
    get: {responses: {"200": {description: ok, content: {application/json: {schema: {oneOf: [{$ref: "#/components/schemas/Message"}, {type: object, required: [gone], properties: {gone: {type: boolean}}}]}}}}}}
  /messages/latest:
    get: {responses: {"200": {description: text, content: {text/plain: {}}}}}
components:
  schemas:
    Message:
      type: object
      required: [id, status, segments]
      additionalProperties: false
      properties:
        id: {type: string, format: uuid}
        status: {type: string, enum: [QUEUED, SENT]}
        segments: {type: integer, minimum: 1}
        to: {type: string, pattern: "^\\+\\d{8,15}$"}
        at: {type: string, format: date-time, nullable: true}
        parts: {type: array, maxItems: 2, items: {$ref: "#/components/schemas/Message"}}
`

func TestContract(t *testing.T) {
	doc, err := convert.ParseYAML([]byte(spec))
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(doc)
	if err != nil {
		t.Fatal(err)
	}
	const good = `{"id":"11111111-2222-4333-8444-555555555555","status":"SENT","segments":1`
	for _, x := range []struct {
		method, url string
		status      int
		ct, body    string
		want        string
	}{
		{"POST", "http://qa/api/v2/messages", 202, "application/json; charset=utf-8", good + `,"at":null,"to":"+491701234567"}`, ""},
		{"POST", "http://qa/messages", 202, "application/json", `{"id":"x","status":"LOST","segments":1.5,"new":1,"to":"12"}`,
			`$.id "x" is not a valid uuid|$.status is "LOST", expected one of ["QUEUED","SENT"]|$.segments is number, expected integer|$.new is not described|$.to "12" does not match the pattern ^\+\d{8,15}$`},
		{"POST", "http://qa/messages", 202, "application/json", good + `,"parts":[{"id":5}]}`, `$.parts[0].status is missing|$.parts[0].segments is missing|$.parts[0].id is integer, expected string`},
		{"POST", "http://qa/messages", 422, "application/json", `{}`, `$.error is missing`},
		{"POST", "http://qa/messages", 500, "application/json", `{}`, `status 500 is not described`},
		{"POST", "http://qa/messages", 202, "text/html", `<p>`, `content type "text/html" is not described, expected application/json`},
		{"GET", "http://qa/messages/5", 200, "application/json", `{"gone":true}`, ""},
		{"GET", "http://qa/messages/latest", 200, "text/plain", `x`, ""},
		{"DELETE", "http://qa/messages/5", 200, "", ``, `DELETE is not described for this address`},
		{"GET", "http://qa/other", 200, "", ``, `this address is not described`},
	} {
		if got := strings.Join(c.Check(x.method, x.url, x.status, x.ct, []byte(x.body)), "|"); got != x.want {
			t.Errorf("%s %s %d:\n got %s\nwant %s", x.method, x.url, x.status, got, x.want)
		}
	}
	if bad := c.Check("GET", "http://qa/messages/5", 200, "application/json", []byte(`{"x":1}`)); len(bad) != 1 || !strings.Contains(bad[0], "none of the 2") {
		t.Error(bad)
	}
	cov := c.Coverage()
	if cov.Covered != 3 || cov.Total != 3 || fmt.Sprint(cov.Operations[0].Tested, cov.Operations[0].Failed) != "[202 4XX] 5" {
		t.Errorf("%+v", cov)
	}
}
