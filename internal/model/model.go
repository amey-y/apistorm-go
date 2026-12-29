// Package model holds the documents people edit: collections, requests and environments.
package model

import (
	"bytes"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"strings"

	"apistorm/internal/ojson"
)

// Text is a string that also accepts numbers, booleans and null, which imported files often contain.
type Text string

func (t *Text) UnmarshalJSON(b []byte) error {
	if len(b) > 0 && b[0] == '"' {
		var s string
		if err := json.Unmarshal(b, &s); err != nil {
			return err
		}
		*t = Text(s)
		return nil
	}
	v, err := ojson.Parse(b)
	if err != nil {
		return err
	}
	*t = Text(ojson.String(v))
	return nil
}

// KV is a row in a key/value table: a parameter, header, form field or variable.
type KV struct {
	Key         string `json:"key"`
	Value       Text   `json:"value"`
	Enabled     *bool  `json:"enabled,omitempty"` // missing means enabled
	Description string `json:"description,omitempty"`
	Secret      bool   `json:"secret,omitempty"`

	Type        string `json:"type,omitempty"` // form fields: text or file
	FileName    string `json:"fileName,omitempty"`
	ContentType string `json:"contentType,omitempty"`
	Data        string `json:"data,omitempty"` // base64
}

func (k KV) On() bool { return (k.Enabled == nil || *k.Enabled) && k.Key != "" }

func Bool(b bool) *bool { return &b }

func Pair(k, v string) KV { return KV{Key: k, Value: Text(v), Enabled: Bool(true)} }

func Enabled(list []KV) []KV {
	out := make([]KV, 0, len(list))
	for _, x := range list {
		if x.On() {
			out = append(out, x)
		}
	}
	return out
}

type GraphQL struct {
	Query     string `json:"query"`
	Variables Text   `json:"variables"`
}

type Body struct {
	Mode    string  `json:"mode"` // none json text xml urlencoded formdata graphql
	Raw     string  `json:"raw"`
	Form    []KV    `json:"form"`
	GraphQL GraphQL `json:"graphql"`
}

// Auth keeps the settings of every auth type; `type` selects which ones apply.
type Auth map[string]any

func (a Auth) Type() string {
	if t := a.S("type"); t != "" {
		return t
	}
	return "none"
}

func (a Auth) S(k string) string {
	switch v := a[k].(type) {
	case nil:
		return ""
	case string:
		return v
	default:
		return ojson.String(ojson.From(v))
	}
}

// Or returns the default only when the setting is missing, so an empty prefix stays empty.
func (a Auth) Or(k, def string) string {
	if v, ok := a[k]; !ok || v == nil {
		return def
	}
	return a.S(k)
}

func (a Auth) Bool(k string, def bool) bool {
	if v, ok := a[k].(bool); ok {
		return v
	}
	return def
}

func (a Auth) KVs(k string) []KV {
	raw, err := json.Marshal(a[k])
	if err != nil {
		return nil
	}
	var out []KV
	_ = json.Unmarshal(raw, &out)
	return out
}

type Assertion struct {
	Type    string `json:"type"` // status responseTime bodyContains jsonPath header
	Path    string `json:"path,omitempty"`
	Op      string `json:"op,omitempty"`
	Value   Text   `json:"value"`
	Name    string `json:"name,omitempty"`
	Enabled *bool  `json:"enabled,omitempty"`
}

type Extract struct {
	Var     string `json:"var"`
	From    string `json:"from"` // json header regex status
	Path    string `json:"path"`
	Enabled *bool  `json:"enabled,omitempty"`
}

type Settings struct {
	TimeoutMs       int    `json:"timeoutMs"`
	FollowRedirects *bool  `json:"followRedirects,omitempty"`
	Insecure        bool   `json:"insecure"`
	HTTPVersion     string `json:"httpVersion,omitempty"` // "" picks the best one; "1.1" forces HTTP/1.1
}

type Scripts struct {
	Pre  string `json:"pre"`
	Post string `json:"post"`
}

func (s Scripts) Any() bool {
	return strings.TrimSpace(s.Pre) != "" || strings.TrimSpace(s.Post) != ""
}

type Callback struct {
	CorrelateBy string `json:"correlateBy"` // auto or response
	From        string `json:"from"`
	Path        string `json:"path"`
}

type Request struct {
	ID          string      `json:"id"`
	Rev         int64       `json:"rev,omitempty"`
	Name        string      `json:"name"`
	Method      string      `json:"method"`
	URL         string      `json:"url"`
	Params      []KV        `json:"params"`
	Headers     []KV        `json:"headers"`
	Body        Body        `json:"body"`
	Auth        Auth        `json:"auth"`
	Assertions  []Assertion `json:"assertions"`
	Extract     []Extract   `json:"extract"`
	Settings    Settings    `json:"settings"`
	Scripts     Scripts     `json:"scripts"`
	Callback    Callback    `json:"callback"`
	Protocol    string      `json:"protocol"`
	Folder      string      `json:"folder"`
	Description string      `json:"description"`

	WS             json.RawMessage `json:"ws,omitempty"`
	GRPC           json.RawMessage `json:"grpc,omitempty"`
	PostmanScripts json.RawMessage `json:"postmanScripts,omitempty"`
	Compare        json.RawMessage `json:"compare,omitempty"` // rules for the multi-host comparison
}

func NewRequest() *Request {
	r := &Request{Name: "New request"}
	r.Normalize()
	return r
}

// Normalize fills in everything the rest of the code relies on.
func (r *Request) Normalize() *Request {
	if r.ID == "" {
		r.ID = UUID()
	}
	if r.Method = strings.ToUpper(strings.TrimSpace(r.Method)); r.Method == "" {
		r.Method = "GET"
	}
	if r.Body.Mode == "" {
		r.Body.Mode = "none"
	}
	if r.Protocol == "" {
		r.Protocol = "http"
	}
	if r.Auth == nil {
		r.Auth = Auth{"type": "inherit"}
	} else if r.Auth.S("type") == "" {
		r.Auth["type"] = "inherit"
	}
	if r.Settings.TimeoutMs <= 0 {
		r.Settings.TimeoutMs = 30000
	}
	if r.Settings.FollowRedirects == nil {
		r.Settings.FollowRedirects = Bool(true)
	}
	if r.Callback.CorrelateBy == "" {
		r.Callback.CorrelateBy = "auto"
	}
	if r.Callback.From == "" {
		r.Callback.From = "json"
	}
	// the page expects arrays, never null
	if r.Params == nil {
		r.Params = []KV{}
	}
	if r.Headers == nil {
		r.Headers = []KV{}
	}
	if r.Body.Form == nil {
		r.Body.Form = []KV{}
	}
	if r.Assertions == nil {
		r.Assertions = []Assertion{}
	}
	if r.Extract == nil {
		r.Extract = []Extract{}
	}
	return r
}

func (r *Request) IsHTTP() bool { return r.Protocol == "" || r.Protocol == "http" }

func (r *Request) Clone() *Request { return clone(r) }

type Collection struct {
	ID          string     `json:"id"`
	Rev         int64      `json:"rev,omitempty"`
	Name        string     `json:"name"`
	Description string     `json:"description"`
	Variables   []KV       `json:"variables"`
	Auth        Auth       `json:"auth"`
	Scripts     Scripts    `json:"scripts"`
	Requests    []*Request `json:"requests"`
}

func (c *Collection) Normalize() *Collection {
	if c.ID == "" {
		c.ID = UUID()
	}
	if c.Name == "" {
		c.Name = "New collection"
	}
	if c.Variables == nil {
		c.Variables = []KV{}
	}
	if c.Auth == nil {
		c.Auth = Auth{"type": "none"}
	}
	if c.Requests == nil {
		c.Requests = []*Request{}
	}
	for _, r := range c.Requests {
		r.Normalize()
	}
	return c
}

func (c *Collection) Clone() *Collection { return clone(c) }

// FreshIDs makes an imported or duplicated collection independent of its source.
func (c *Collection) FreshIDs() *Collection {
	c.ID, c.Rev = UUID(), 0
	for _, r := range c.Requests {
		r.ID, r.Rev = UUID(), 0
	}
	return c.Normalize()
}

func (c *Collection) Request(id string) *Request {
	if c != nil {
		for _, r := range c.Requests {
			if r.ID == id {
				return r
			}
		}
	}
	return nil
}

type Environment struct {
	ID        string `json:"id"`
	Rev       int64  `json:"rev,omitempty"`
	Name      string `json:"name"`
	Variables []KV   `json:"variables"`
}

func (e *Environment) Clone() *Environment { return clone(e) }

func clone[T any](v *T) *T {
	raw, err := json.Marshal(v)
	if err != nil {
		panic(fmt.Sprintf("clone: %v", err)) // only plain data types are stored
	}
	out := new(T)
	if err := json.Unmarshal(raw, out); err != nil {
		panic(fmt.Sprintf("clone: %v", err))
	}
	return out
}

// Vars turns a variable list into a lookup map.
func Vars(list []KV) map[string]string {
	m := make(map[string]string, len(list))
	for _, v := range list {
		if v.On() {
			m[v.Key] = string(v.Value)
		}
	}
	return m
}

func UUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// Decode reads JSON into v and reports trailing data as an error.
func Decode(data []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(data))
	if err := d.Decode(v); err != nil {
		return err
	}
	if d.More() {
		return fmt.Errorf("unexpected data after the JSON value")
	}
	return nil
}

// Error is an error with an HTTP status, meant to be shown to the user.
type Error struct {
	Status int
	Msg    string
}

func (e *Error) Error() string { return e.Msg }

func Errf(status int, format string, a ...any) error {
	return &Error{Status: status, Msg: fmt.Sprintf(format, a...)}
}
