// Package engine turns a stored request into bytes on the wire and judges the answer.
package engine

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"net/url"
	"regexp"
	"strings"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/tmpl"
)

type Header [2]string

// Signing shows how a signature was computed.
type Signing struct {
	CanonicalRequest string `json:"canonicalRequest,omitempty"`
	StringToSign     string `json:"stringToSign"`
	Signature        string `json:"signature"`
}

// Prepared is a request that is ready to be sent, or, in raw mode, ready to be exported.
type Prepared struct {
	Method  string
	URL     string
	Headers []Header
	Body    []byte
	Signing *Signing

	// raw mode only: exports show these instead of encoded bytes
	FormFields []model.KV
	BasicUser  string
	BasicPass  string
	HasBasic   bool
}

func (p *Prepared) Header(name string) string {
	for _, h := range p.Headers {
		if strings.EqualFold(h[0], name) {
			return h[1]
		}
	}
	return ""
}

func (p *Prepared) hasHeader(name string) bool {
	for _, h := range p.Headers {
		if strings.EqualFold(h[0], name) {
			return true
		}
	}
	return false
}

func (p *Prepared) setHeader(name, value string) {
	for i, h := range p.Headers {
		if strings.EqualFold(h[0], name) {
			p.Headers[i] = Header{name, value}
			return
		}
	}
	p.Headers = append(p.Headers, Header{name, value})
}

func (p *Prepared) removeHeader(name string) {
	out := p.Headers[:0:0]
	for _, h := range p.Headers {
		if !strings.EqualFold(h[0], name) {
			out = append(out, h)
		}
	}
	p.Headers = out
}

// Contains reports whether any part of the request has this text.
func (p *Prepared) Contains(s string) bool {
	if s == "" {
		return false
	}
	if strings.Contains(p.URL, s) || bytes.Contains(p.Body, []byte(s)) {
		return true
	}
	for _, h := range p.Headers {
		if strings.Contains(h[1], s) {
			return true
		}
	}
	return false
}

// EffectiveAuth resolves "inherit".
func EffectiveAuth(r *model.Request, c *model.Collection) model.Auth {
	if r.Auth.Type() != "inherit" {
		return r.Auth
	}
	if c == nil || c.Auth == nil {
		return model.Auth{"type": "none"}
	}
	return c.Auth
}

var (
	hasScheme  = regexp.MustCompile(`(?i)^[a-z][a-z0-9+.-]*://`)
	badPercent = regexp.MustCompile(`%([^0-9A-Fa-f]|[0-9A-Fa-f][^0-9A-Fa-f]|.?$)`)
	unresolved = regexp.MustCompile(`\{\{[^{}]*\}\}`)
)

// escapeURL encodes what a browser would encode, and leaves what is already encoded alone.
func escapeURL(s string) string {
	var sb strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '%' && (i+2 >= len(s) || badPercent.MatchString(s[i:i+3])):
			sb.WriteString("%25")
		case c <= ' ' || c >= 0x7f || strings.IndexByte("\"<>`{}|\\^", c) >= 0:
			const h = "0123456789ABCDEF"
			sb.Write([]byte{'%', h[c>>4], h[c&15]})
		default:
			sb.WriteByte(c)
		}
	}
	return sb.String()
}

// parseURL accepts what people type: no scheme, spaces, unencoded characters.
func parseURL(raw string, ws bool) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, model.Errf(400, `Invalid URL: "(empty)"`)
	}
	if !hasScheme.MatchString(raw) {
		if ws {
			raw = "ws://" + raw
		} else {
			raw = "http://" + raw
		}
	}
	i := strings.Index(raw, "://") + 3
	end := strings.IndexAny(raw[i:], "/?#\\")
	if end < 0 {
		end = len(raw) - i
	}
	host, rest := raw[i:i+end], raw[i+end:]
	if m := unresolved.FindString(host); m != "" {
		return nil, model.Errf(400, "Unresolved variable in host: %s (select an environment that defines it)", m)
	}
	rest, _, _ = strings.Cut(rest, "#")
	u, err := url.Parse(raw[:i] + host + escapeURL(rest))
	if err != nil || u.Hostname() == "" {
		return nil, model.Errf(400, "Invalid URL: %q", raw)
	}
	u.Scheme = strings.ToLower(u.Scheme)
	switch u.Scheme {
	case "http", "https":
	case "ws", "wss":
		if !ws {
			return nil, model.Errf(400, "Unsupported protocol %s:", u.Scheme)
		}
	default:
		if ws {
			return nil, model.Errf(400, "WebSocket URLs must start with ws:// or wss://")
		}
		return nil, model.Errf(400, "Unsupported protocol %s:", u.Scheme)
	}
	if u.Path == "" {
		u.Path = "/"
	}
	return u, nil
}

func addQuery(u *url.URL, k, v string) {
	if u.RawQuery != "" {
		u.RawQuery += "&"
	}
	u.RawQuery += url.QueryEscape(k) + "=" + url.QueryEscape(v)
}

// keepVars URL-encodes a value but leaves {{variables}} readable.
func keepVars(s string) string {
	s = strings.ReplaceAll(url.QueryEscape(s), "+", "%20")
	return strings.NewReplacer("%7B%7B", "{{", "%7D%7D", "}}", "%24", "$").Replace(s)
}

// Prepare resolves variables, auth and body. With c.Raw it keeps the variables, for exports.
func Prepare(r *model.Request, c *tmpl.Ctx, col *model.Collection, tok *Token) (*Prepared, error) {
	auth := EffectiveAuth(r, col)
	p := &Prepared{Method: strings.ToUpper(c.Expand(r.Method))}
	queryKey := auth.Type() == "apikey" && auth.S("in") == "query" && auth.S("key") != ""
	if c.Raw {
		p.URL = strings.TrimSpace(r.URL)
		var qs []string
		for _, q := range model.Enabled(r.Params) {
			qs = append(qs, keepVars(q.Key)+"="+keepVars(string(q.Value)))
		}
		if queryKey {
			qs = append(qs, keepVars(auth.S("key"))+"="+keepVars(auth.S("value")))
		}
		if len(qs) > 0 {
			sep := "?"
			if strings.Contains(p.URL, "?") {
				sep = "&"
			}
			p.URL += sep + strings.Join(qs, "&")
		}
	} else {
		u, err := parseURL(c.Expand(r.URL), r.Protocol == "ws")
		if err != nil {
			return nil, err
		}
		for _, q := range model.Enabled(r.Params) {
			addQuery(u, c.Expand(q.Key), c.Expand(string(q.Value)))
		}
		if queryKey {
			addQuery(u, c.Expand(auth.S("key")), c.Expand(auth.S("value")))
		}
		p.URL = u.String()
	}
	for _, h := range model.Enabled(r.Headers) {
		p.Headers = append(p.Headers, Header{strings.TrimSpace(c.Expand(h.Key)), c.Expand(string(h.Value))})
	}

	switch auth.Type() {
	case "bearer":
		if !p.hasHeader("authorization") {
			prefix := auth.S("prefix")
			if prefix == "" {
				prefix = "Bearer"
			}
			p.setHeader("Authorization", prefix+" "+c.Expand(auth.S("token")))
		}
	case "basic":
		if p.hasHeader("authorization") {
			break
		}
		if c.Raw {
			p.HasBasic, p.BasicUser, p.BasicPass = true, auth.S("username"), auth.S("password")
		} else {
			cred := c.Expand(auth.S("username")) + ":" + c.Expand(auth.S("password"))
			p.setHeader("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(cred)))
		}
	case "apikey":
		if auth.S("key") != "" && !queryKey {
			p.Headers = append(p.Headers, Header{c.Expand(auth.S("key")), c.Expand(auth.S("value"))})
		}
	}

	if err := p.setBody(r, c); err != nil {
		return nil, err
	}
	return p, p.sign(auth, c, tok)
}

func (p *Prepared) setBody(r *model.Request, c *tmpl.Ctx) error {
	contentType := func(ct string) {
		if !p.hasHeader("content-type") {
			p.setHeader("Content-Type", ct)
		}
	}
	switch r.Body.Mode {
	case "json":
		p.Body = []byte(c.Expand(r.Body.Raw))
		contentType("application/json")
	case "xml":
		p.Body = []byte(c.Expand(r.Body.Raw))
		contentType("application/xml")
	case "text":
		p.Body = []byte(c.Expand(r.Body.Raw))
		contentType("text/plain")
	case "urlencoded":
		enc := url.QueryEscape
		if c.Raw {
			enc = keepVars
		}
		var parts []string
		for _, f := range model.Enabled(r.Body.Form) {
			parts = append(parts, enc(c.Expand(f.Key))+"="+enc(c.Expand(string(f.Value))))
		}
		p.Body = []byte(strings.Join(parts, "&"))
		contentType("application/x-www-form-urlencoded")
	case "formdata":
		p.removeHeader("content-type")
		if c.Raw {
			p.FormFields = model.Enabled(r.Body.Form)
			if p.FormFields == nil {
				p.FormFields = []model.KV{}
			}
			return nil
		}
		body, ct, err := multipartBody(model.Enabled(r.Body.Form), c)
		if err != nil {
			return err
		}
		p.Body = body
		p.setHeader("Content-Type", ct)
	case "graphql":
		var vars any = ojson.New()
		if txt := strings.TrimSpace(c.Expand(string(r.Body.GraphQL.Variables))); txt != "" {
			v, err := ojson.Parse([]byte(txt))
			switch {
			case err == nil:
				vars = v
			case c.Raw:
				vars = txt
			default:
				return model.Errf(400, "GraphQL variables are not valid JSON")
			}
		}
		p.Body = []byte(ojson.Compact(ojson.Of("query", c.Expand(r.Body.GraphQL.Query), "variables", vars)))
		contentType("application/json")
	}
	return nil
}

func multipartBody(fields []model.KV, c *tmpl.Ctx) ([]byte, string, error) {
	var rnd [12]byte
	_, _ = rand.Read(rnd[:])
	boundary := "----ApiStormBoundary" + hex.EncodeToString(rnd[:])
	clean := strings.NewReplacer("\"", "%22", "\r", "%0D", "\n", "%0A")
	var b bytes.Buffer
	for _, f := range fields {
		b.WriteString("--" + boundary + "\r\nContent-Disposition: form-data; name=\"" + clean.Replace(c.Expand(f.Key)) + "\"")
		if f.Type != "file" {
			b.WriteString("\r\n\r\n" + c.Expand(string(f.Value)) + "\r\n")
			continue
		}
		name, ct := f.FileName, f.ContentType
		if name == "" {
			name = "file"
		}
		if ct == "" {
			ct = "application/octet-stream"
		}
		data, err := base64.StdEncoding.DecodeString(f.Data)
		if err != nil {
			return nil, "", model.Errf(400, "The file in form field %q is damaged. Attach it again.", f.Key)
		}
		b.WriteString("; filename=\"" + clean.Replace(name) + "\"\r\nContent-Type: " + clean.Replace(ct) + "\r\n\r\n")
		b.Write(data)
		b.WriteString("\r\n")
	}
	b.WriteString("--" + boundary + "--\r\n")
	return b.Bytes(), "multipart/form-data; boundary=" + boundary, nil
}
