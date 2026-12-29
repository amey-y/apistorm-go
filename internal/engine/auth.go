package engine

import (
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"hash"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/tmpl"
)

// sign applies the auth types that need the final URL and body.
func (p *Prepared) sign(a model.Auth, c *tmpl.Ctx, tok *Token) error {
	t := a.Type()
	if t != "oauth2" && t != "jwt" && t != "hmac" && t != "awsv4" {
		return nil
	}
	if c.Raw {
		label := map[string]string{"oauth2": "<OAuth 2.0 access token>", "jwt": "<JWT generated per request>", "hmac": "<HMAC signature>", "awsv4": "<AWS SigV4 signature>"}[t]
		switch {
		case t == "hmac":
			p.Headers = append(p.Headers, Header{or(a.S("headerName"), "X-Signature"), label})
		case t == "jwt" && a.S("addTo") == "query":
			sep := "?"
			if strings.Contains(p.URL, "?") {
				sep = "&"
			}
			p.URL += sep + or(a.S("queryParam"), "token") + "=" + label
		case t == "awsv4":
			p.Headers = append(p.Headers, Header{"Authorization", label})
		default:
			p.Headers = append(p.Headers, Header{or(a.S("headerName"), "Authorization"), strings.TrimSpace(a.Or("prefix", "Bearer") + " " + label)})
		}
		return nil
	}
	place := func(token, prefix, param string) {
		if a.S("addTo") == "query" {
			p.setQuery(or(a.S("queryParam"), param), token)
			return
		}
		p.setHeader(or(a.S("headerName"), "Authorization"), strings.TrimSpace(prefix+" "+token))
	}
	switch t {
	case "oauth2":
		if tok == nil || tok.AccessToken == "" {
			return model.Errf(400, `OAuth 2.0: no access token (click "Get new token" in the Auth tab)`)
		}
		typ := tok.TokenType
		if typ == "" || strings.EqualFold(typ, "bearer") {
			typ = "Bearer"
		}
		place(tok.AccessToken, a.Or("prefix", typ), "access_token")
	case "jwt":
		j, err := jwtFromAuth(a, c.Expand)
		if err != nil {
			return err
		}
		place(j, a.Or("prefix", "Bearer"), "token")
	case "hmac":
		return p.signHMAC(a, c.Expand)
	case "awsv4":
		return p.signAWS(a, c.Expand, time.Now())
	}
	return nil
}

func or(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

// setQuery replaces a query parameter without reordering or re-encoding the others.
func (p *Prepared) setQuery(k, v string) {
	u, err := url.Parse(p.URL)
	if err != nil {
		return
	}
	var keep []string
	for _, part := range strings.Split(u.RawQuery, "&") {
		name, _, _ := strings.Cut(part, "=")
		if n, err := url.QueryUnescape(name); part != "" && (err != nil || n != k) {
			keep = append(keep, part)
		}
	}
	u.RawQuery = strings.Join(append(keep, url.QueryEscape(k)+"="+url.QueryEscape(v)), "&")
	p.URL = u.String()
}

/* ------------------------------------------------------------- OAuth 2.0 */

type Token struct {
	Key          string `json:"key,omitempty"`
	AccessToken  string `json:"accessToken"`
	TokenType    string `json:"tokenType"`
	RefreshToken string `json:"refreshToken,omitempty"`
	IDToken      string `json:"idToken,omitempty"`
	Scope        string `json:"scope"`
	ExpiresAt    int64  `json:"expiresAt,omitempty"` // Unix milliseconds, 0 when unknown
	ObtainedAt   int64  `json:"obtainedAt"`
	GrantType    string `json:"grantType"`
	TokenURL     string `json:"tokenUrl"`
}

func (t *Token) fresh() bool {
	return t != nil && (t.ExpiresAt == 0 || t.ExpiresAt-time.Now().UnixMilli() > 30_000)
}

// Info is what the page may see.
func (t *Token) Info() any {
	if t == nil {
		return nil
	}
	var exp any
	if t.ExpiresAt > 0 {
		exp = t.ExpiresAt
	}
	return map[string]any{"key": t.Key, "tokenType": t.TokenType, "accessToken": t.AccessToken, "expiresAt": exp,
		"obtainedAt": t.ObtainedAt, "hasRefreshToken": t.RefreshToken != "", "scope": t.Scope, "grantType": t.GrantType}
}

type flight struct {
	done chan struct{}
	tok  *Token
	err  error
}

type pendingAuth struct {
	cfg      model.Auth
	verifier string
	redirect string
	at       time.Time
}

// Tokens caches OAuth 2.0 tokens. Requests with the same settings share one token, and
// concurrent callers share one token request.
type Tokens struct {
	mu      sync.Mutex
	m       map[string]*Token
	flying  map[string]*flight
	pending map[string]pendingAuth
	Save    func(map[string]*Token) // called with a copy after every change
}

func NewTokens(m map[string]*Token) *Tokens {
	if m == nil {
		m = map[string]*Token{}
	}
	return &Tokens{m: m, flying: map[string]*flight{}, pending: map[string]pendingAuth{}}
}

func (ts *Tokens) change(fn func()) {
	ts.mu.Lock()
	fn()
	cp := make(map[string]*Token, len(ts.m))
	for k, v := range ts.m {
		cp[k] = v
	}
	save := ts.Save
	ts.mu.Unlock()
	if save != nil {
		save(cp)
	}
}

func (ts *Tokens) Delete(key string) { ts.change(func() { delete(ts.m, key) }) }
func (ts *Tokens) Clear()            { ts.change(func() { clear(ts.m) }) }

func (ts *Tokens) Peek(cfg model.Auth, expand func(string) string) *Token {
	key := oauthKey(expandAuth(cfg, expand))
	ts.mu.Lock()
	defer ts.mu.Unlock()
	return withKey(ts.m[key], key)
}

func withKey(t *Token, key string) *Token {
	if t == nil {
		return nil
	}
	c := *t
	c.Key = key
	return &c
}

func expandAuth(a model.Auth, expand func(string) string) model.Auth {
	out := model.Auth{}
	for k, v := range a {
		if s, ok := v.(string); ok {
			out[k] = expand(s)
		} else {
			out[k] = v
		}
	}
	if extra := a.KVs("extraParams"); extra != nil {
		for i := range extra {
			extra[i].Key, extra[i].Value = expand(extra[i].Key), model.Text(expand(string(extra[i].Value)))
		}
		out["extraParams"] = extra
	}
	if out.S("grantType") == "" {
		out["grantType"] = "client_credentials"
	}
	return out
}

// oauthKey includes the credentials, so correcting a wrong secret never reuses an old token.
func oauthKey(c model.Auth) string {
	parts := []string{}
	for _, k := range []string{"tokenUrl", "clientId", "clientSecret", "grantType", "scope", "audience", "username", "password"} {
		parts = append(parts, c.S(k))
	}
	raw, _ := json.Marshal(parts)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])[:24]
}

// Get returns a valid token, fetching or refreshing it when needed.
func (ts *Tokens) Get(cfg model.Auth, expand func(string) string, force, insecure bool) (*Token, error) {
	c := expandAuth(cfg, expand)
	key := oauthKey(c)
	ts.mu.Lock()
	cached := ts.m[key]
	if !force && cached.fresh() {
		ts.mu.Unlock()
		return withKey(cached, key), nil
	}
	if f := ts.flying[key]; f != nil {
		ts.mu.Unlock()
		<-f.done
		return withKey(f.tok, key), f.err
	}
	f := &flight{done: make(chan struct{})}
	ts.flying[key] = f
	ts.mu.Unlock()

	f.tok, f.err = fetchToken(c, cached, insecure)
	if f.err == nil {
		ts.change(func() { ts.m[key] = f.tok; delete(ts.flying, key) })
	} else {
		ts.mu.Lock()
		delete(ts.flying, key)
		ts.mu.Unlock()
	}
	close(f.done)
	return withKey(f.tok, key), f.err
}

func fetchToken(c model.Auth, cached *Token, insecure bool) (*Token, error) {
	grant := c.S("grantType")
	if cached != nil && cached.RefreshToken != "" && grant != "client_credentials" {
		t, err := tokenRequest(c, insecure, "grant_type", "refresh_token", "refresh_token", cached.RefreshToken, "scope", c.S("scope"))
		if err == nil {
			t.RefreshToken = or(t.RefreshToken, cached.RefreshToken)
			return t, nil
		}
	}
	switch grant {
	case "client_credentials":
		return tokenRequest(c, insecure, "grant_type", grant, "scope", c.S("scope"), "audience", c.S("audience"), "resource", c.S("resource"))
	case "password":
		return tokenRequest(c, insecure, "grant_type", grant, "username", c.S("username"), "password", c.S("password"), "scope", c.S("scope"), "audience", c.S("audience"))
	case "authorization_code":
		return nil, model.Errf(401, `OAuth 2.0: no valid token yet. Open the Auth tab and click "Get new token" to sign in.`)
	}
	return nil, model.Errf(400, "OAuth 2.0 grant type %q is not supported", grant)
}

func tokenRequest(c model.Auth, insecure bool, kv ...string) (*Token, error) {
	if c.S("tokenUrl") == "" {
		return nil, model.Errf(400, "OAuth 2.0: the token URL is empty")
	}
	var form []string
	add := func(k, v string) { form = append(form, url.QueryEscape(k)+"="+url.QueryEscape(v)) }
	for i := 0; i+1 < len(kv); i += 2 {
		if kv[i+1] != "" {
			add(kv[i], kv[i+1])
		}
	}
	for _, p := range model.Enabled(c.KVs("extraParams")) {
		add(p.Key, string(p.Value))
	}
	p := &Prepared{Method: "POST", Headers: []Header{{"Content-Type", "application/x-www-form-urlencoded"}, {"Accept", "application/json"}}}
	id, secret := c.S("clientId"), c.S("clientSecret")
	if or(c.S("clientAuth"), "basic") == "basic" && id != "" {
		p.setHeader("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(url.QueryEscape(id)+":"+url.QueryEscape(secret))))
	} else {
		if id != "" {
			add("client_id", id)
		}
		if secret != "" {
			add("client_secret", secret)
		}
	}
	u, err := parseURL(c.S("tokenUrl"), false)
	if err != nil {
		return nil, err
	}
	p.URL, p.Body = u.String(), []byte(strings.Join(form, "&"))
	res := Send(p, SendOpts{Timeout: 30 * time.Second, Follow: true, Insecure: insecure})
	if res.Err != "" {
		return nil, model.Errf(502, "OAuth 2.0 token request failed: %s", res.Err)
	}
	get := func(k string) string { return "" }
	if v, err := ojson.Parse(res.Body); err == nil {
		if o, ok := v.(*ojson.Object); ok {
			get = func(k string) string { return ojson.String(o.V(k)) }
		}
	} else if q, err := url.ParseQuery(string(res.Body)); err == nil {
		get = q.Get
	}
	if res.Status >= 400 || get("access_token") == "" {
		why := or(get("error_description"), or(get("error"), or(cut(string(res.Body), 200), "HTTP "+strconv.Itoa(res.Status))))
		return nil, model.Errf(502, "OAuth 2.0 token request failed (%d): %s", res.Status, why)
	}
	now := time.Now().UnixMilli()
	t := &Token{AccessToken: get("access_token"), TokenType: or(get("token_type"), "Bearer"), RefreshToken: get("refresh_token"), IDToken: get("id_token"),
		Scope: or(get("scope"), c.S("scope")), ObtainedAt: now, GrantType: c.S("grantType"), TokenURL: c.S("tokenUrl")}
	if s, err := strconv.ParseFloat(get("expires_in"), 64); err == nil && s > 0 {
		t.ExpiresAt = now + int64(s*1000)
	}
	return t, nil
}

func cut(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && s[n]&0xC0 == 0x80 {
		n--
	}
	return s[:n]
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// StartAuthorization begins the authorization code flow and returns the sign-in URL.
func (ts *Tokens) StartAuthorization(cfg model.Auth, expand func(string) string, redirect string) (string, error) {
	c := expandAuth(cfg, expand)
	c["grantType"] = "authorization_code"
	if c.S("authUrl") == "" {
		return "", model.Errf(400, "OAuth 2.0: the authorization URL is empty")
	}
	u, err := parseURL(c.S("authUrl"), false)
	if err != nil {
		return "", err
	}
	var v [32]byte
	_, _ = rand.Read(v[:])
	state, verifier := randomHex(16), base64.RawURLEncoding.EncodeToString(v[:])
	ts.mu.Lock()
	for k, p := range ts.pending {
		if time.Since(p.at) > 15*time.Minute {
			delete(ts.pending, k)
		}
	}
	ts.pending[state] = pendingAuth{c, verifier, redirect, time.Now()}
	ts.mu.Unlock()
	q := u.Query()
	q.Set("response_type", "code")
	q.Set("client_id", c.S("clientId"))
	q.Set("redirect_uri", redirect)
	q.Set("state", state)
	for _, k := range []string{"scope", "audience"} {
		if c.S(k) != "" {
			q.Set(k, c.S(k))
		}
	}
	if c.Bool("pkce", true) {
		sum := sha256.Sum256([]byte(verifier))
		q.Set("code_challenge", base64.RawURLEncoding.EncodeToString(sum[:]))
		q.Set("code_challenge_method", "S256")
	}
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// FinishAuthorization exchanges the code the provider sent back.
func (ts *Tokens) FinishAuthorization(state, code string) (*Token, error) {
	ts.mu.Lock()
	p, ok := ts.pending[state]
	delete(ts.pending, state)
	ts.mu.Unlock()
	if !ok || time.Since(p.at) > 15*time.Minute {
		return nil, model.Errf(400, "Unknown or expired sign-in attempt. Start again from the Auth tab.")
	}
	verifier := ""
	if p.cfg.Bool("pkce", true) {
		verifier = p.verifier
	}
	t, err := tokenRequest(p.cfg, false, "grant_type", "authorization_code", "code", code, "redirect_uri", p.redirect, "code_verifier", verifier)
	if err != nil {
		return nil, err
	}
	key := oauthKey(p.cfg)
	ts.change(func() { ts.m[key] = t })
	return withKey(t, key), nil
}

/* ------------------------------------------------------------------- JWT */

var JWTAlgorithms = []string{"HS256", "HS384", "HS512", "RS256", "RS384", "RS512", "PS256", "PS384", "PS512", "ES256", "ES384", "ES512", "EdDSA"}

// SignJWT signs header and payload, both JSON objects.
func SignJWT(alg, secret string, secretBase64 bool, privateKey string, header, payload *ojson.Object) (string, error) {
	if !slices.Contains(JWTAlgorithms, alg) {
		return "", model.Errf(400, "JWT: unsupported algorithm %s", alg)
	}
	h := ojson.Of("alg", alg, "typ", "JWT")
	if header != nil {
		for _, k := range header.Keys {
			h.Set(k, header.V(k))
		}
	}
	enc := base64.RawURLEncoding.EncodeToString
	input := enc([]byte(ojson.Compact(h))) + "." + enc([]byte(ojson.Compact(payload)))
	sig, err := jwtSignature(alg, secret, secretBase64, privateKey, []byte(input))
	if err != nil {
		return "", model.Errf(400, "JWT signing failed: %v", err)
	}
	return input + "." + enc(sig), nil
}

func jwtSignature(alg, secret string, secretBase64 bool, privateKey string, input []byte) ([]byte, error) {
	h := map[string]crypto.Hash{"256": crypto.SHA256, "384": crypto.SHA384, "512": crypto.SHA512}[alg[2:min(5, len(alg))]]
	if strings.HasPrefix(alg, "HS") {
		key := []byte(secret)
		if secretBase64 {
			key = lenientBase64(secret)
		}
		m := hmac.New(h.New, key)
		m.Write(input)
		return m.Sum(nil), nil
	}
	key, err := parseKey(privateKey)
	if err != nil {
		return nil, err
	}
	if alg == "EdDSA" {
		k, ok := key.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("EdDSA needs an Ed25519 private key")
		}
		return ed25519.Sign(k, input), nil
	}
	d := h.New()
	d.Write(input)
	sum := d.Sum(nil)
	if strings.HasPrefix(alg, "ES") {
		k, ok := key.(*ecdsa.PrivateKey)
		if !ok {
			return nil, errors.New(alg + " needs an EC private key")
		}
		r, s, err := ecdsa.Sign(rand.Reader, k, sum)
		if err != nil {
			return nil, err
		}
		n := (k.Curve.Params().BitSize + 7) / 8
		return append(r.FillBytes(make([]byte, n)), s.FillBytes(make([]byte, n))...), nil
	}
	k, ok := key.(*rsa.PrivateKey)
	if !ok {
		return nil, errors.New(alg + " needs an RSA private key")
	}
	if strings.HasPrefix(alg, "PS") {
		return rsa.SignPSS(rand.Reader, k, h, sum, &rsa.PSSOptions{SaltLength: rsa.PSSSaltLengthEqualsHash, Hash: h})
	}
	return rsa.SignPKCS1v15(rand.Reader, k, h, sum)
}

func parseKey(s string) (any, error) {
	if strings.TrimSpace(s) == "" {
		return nil, errors.New("a PEM private key is required for this algorithm")
	}
	b, _ := pem.Decode([]byte(strings.TrimSpace(strings.ReplaceAll(s, `\n`, "\n"))))
	if b == nil {
		return nil, errors.New("the private key is not in PEM format")
	}
	if k, err := x509.ParsePKCS8PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParsePKCS1PrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	if k, err := x509.ParseECPrivateKey(b.Bytes); err == nil {
		return k, nil
	}
	return nil, errors.New("the private key cannot be read (encrypted keys are not supported)")
}

// lenientBase64 accepts both alphabets, with or without padding.
func lenientBase64(s string) []byte {
	s = strings.NewReplacer("-", "+", "_", "/", "\n", "", "\r", "", " ", "").Replace(s)
	b, _ := base64.RawStdEncoding.DecodeString(strings.TrimRight(s, "="))
	return b
}

type cachedJWT struct {
	token string
	until time.Time
}

var (
	jwtMu    sync.Mutex
	jwtCache = map[string]cachedJWT{}
)

func jwtFromAuth(a model.Auth, expand func(string) string) (string, error) {
	object := func(field string) (*ojson.Object, error) {
		txt := strings.TrimSpace(expand(a.S(field)))
		if txt == "" {
			return ojson.New(), nil
		}
		v, err := ojson.Parse([]byte(txt))
		if err != nil {
			return nil, model.Errf(400, "JWT %s is not valid JSON: %v", field, err)
		}
		o, ok := v.(*ojson.Object)
		if !ok {
			return nil, model.Errf(400, "JWT %s must be a JSON object", field)
		}
		return o, nil
	}
	payload, err := object("payload")
	if err != nil {
		return "", err
	}
	header, err := object("header")
	if err != nil {
		return "", err
	}
	alg, secret, private := or(a.S("algorithm"), "HS256"), expand(a.S("secret")), expand(a.S("privateKey"))
	reuse, _ := strconv.ParseFloat(a.S("reuseSeconds"), 64)
	key := ""
	if reuse > 0 {
		sum := sha256.Sum256([]byte(strings.Join([]string{alg, secret, private, ojson.Compact(header), ojson.Compact(payload), a.S("expiresIn")}, "\x00")))
		key = string(sum[:])
		jwtMu.Lock()
		c, ok := jwtCache[key]
		jwtMu.Unlock()
		if ok && time.Now().Before(c.until) {
			return c.token, nil
		}
	}
	now := time.Now().Unix()
	if a.Bool("addIat", true) && !payload.Has("iat") {
		payload.Set("iat", json.Number(strconv.FormatInt(now, 10)))
	}
	if exp, _ := strconv.ParseFloat(a.S("expiresIn"), 64); exp > 0 && !payload.Has("exp") {
		payload.Set("exp", json.Number(strconv.FormatInt(now+int64(exp), 10)))
	}
	if a.Bool("addJti", false) && !payload.Has("jti") {
		payload.Set("jti", model.UUID())
	}
	tok, err := SignJWT(alg, secret, a.Bool("secretBase64", false), private, header, payload)
	if err == nil && key != "" {
		jwtMu.Lock()
		if len(jwtCache) > 1000 {
			clear(jwtCache)
		}
		jwtCache[key] = cachedJWT{tok, time.Now().Add(time.Duration(reuse * float64(time.Second)))}
		jwtMu.Unlock()
	}
	return tok, err
}

/* ------------------------------------------------------------------ HMAC */

func hasher(name string) func() hash.Hash {
	switch strings.ToLower(strings.ReplaceAll(name, "-", "")) {
	case "", "sha256":
		return sha256.New
	case "sha1":
		return sha1.New
	case "md5":
		return md5.New
	case "sha384":
		return sha512.New384
	case "sha512":
		return sha512.New
	}
	return nil
}

func sum(h func() hash.Hash, b []byte) []byte {
	d := h()
	d.Write(b)
	return d.Sum(nil)
}

func mac(h func() hash.Hash, key, b []byte) []byte {
	d := hmac.New(h, key)
	d.Write(b)
	return d.Sum(nil)
}

func encodeBytes(b []byte, enc string) string {
	switch enc {
	case "base64":
		return base64.StdEncoding.EncodeToString(b)
	case "base64url":
		return base64.RawURLEncoding.EncodeToString(b)
	}
	return hex.EncodeToString(b)
}

func decodeBytes(s, enc string) []byte {
	switch enc {
	case "base64", "base64url":
		return lenientBase64(s)
	case "hex":
		b, _ := hex.DecodeString(strings.TrimSpace(s))
		return b
	}
	return []byte(s)
}

var sigToken = regexp.MustCompile(`\{([\w:-]+)\}`)

const defaultStringToSign = "{method}\n{pathAndQuery}\n{timestamp}\n{bodySha256}"

func (p *Prepared) signHMAC(a model.Auth, expand func(string) string) error {
	u, err := url.Parse(p.URL)
	if err != nil {
		return model.Errf(400, "Invalid URL: %q", p.URL)
	}
	now := time.Now()
	pathQuery := u.EscapedPath()
	if u.RawQuery != "" {
		pathQuery += "?" + u.RawQuery
	}
	vals := map[string]string{
		"method": p.Method, "url": p.URL, "host": u.Host, "path": u.EscapedPath(), "query": u.RawQuery, "pathAndQuery": pathQuery, "body": string(p.Body),
		"bodySha256": encodeBytes(sum(sha256.New, p.Body), "hex"), "bodySha256Base64": encodeBytes(sum(sha256.New, p.Body), "base64"),
		"bodyMd5": encodeBytes(sum(md5.New, p.Body), "hex"), "bodyMd5Base64": encodeBytes(sum(md5.New, p.Body), "base64"),
		"timestamp": strconv.FormatInt(now.Unix(), 10), "timestampMs": strconv.FormatInt(now.UnixMilli(), 10),
		"isoTimestamp": now.UTC().Format("2006-01-02T15:04:05.000Z"), "httpDate": now.UTC().Format(http.TimeFormat),
		"nonce": randomHex(16), "contentType": p.Header("content-type"),
	}
	fill := func(s string) string {
		return sigToken.ReplaceAllStringFunc(s, func(m string) string {
			if v, ok := vals[m[1:len(m)-1]]; ok {
				return v
			}
			return m
		})
	}
	extra := a.KVs("extraHeaders")
	if _, set := a["extraHeaders"]; !set {
		extra = []model.KV{model.Pair("X-Timestamp", "{timestamp}")}
	}
	for _, h := range model.Enabled(extra) {
		k, v := expand(h.Key), fill(expand(string(h.Value)))
		vals["header:"+strings.ToLower(k)] = v
		p.setHeader(k, v)
	}
	toSign := fill(strings.ReplaceAll(expand(a.Or("stringToSign", defaultStringToSign)), `\n`, "\n"))
	h := hasher(a.S("algorithm"))
	if h == nil {
		return model.Errf(400, "HMAC signing failed: unknown algorithm %s", a.S("algorithm"))
	}
	sig := encodeBytes(mac(h, decodeBytes(expand(a.S("secret")), a.S("secretEncoding")), []byte(toSign)), a.S("outputEncoding"))
	if a.Bool("uppercase", false) {
		sig = strings.ToUpper(sig)
	}
	vals["signature"] = sig
	if name := expand(a.Or("headerName", "X-Signature")); name != "" {
		p.setHeader(name, fill(expand(or(a.S("headerValue"), "{signature}"))))
	}
	if q := expand(a.S("queryParam")); q != "" {
		p.setQuery(q, sig)
	}
	p.Signing = &Signing{StringToSign: toSign, Signature: sig}
	return nil
}

/* ------------------------------------------------------- AWS Signature v4 */

func rfc3986(s string) string {
	return strings.NewReplacer("+", "%20", "*", "%2A", "%7E", "~").Replace(url.QueryEscape(s))
}

func (p *Prepared) signAWS(a model.Auth, expand func(string) string, now time.Time) error {
	access, secret := expand(a.S("accessKey")), expand(a.S("secretKey"))
	region, service := or(expand(a.S("region")), "us-east-1"), or(expand(a.S("service")), "execute-api")
	if access == "" || secret == "" {
		return model.Errf(400, "AWS Signature: access key and secret key are required")
	}
	u, err := url.Parse(p.URL)
	if err != nil {
		return model.Errf(400, "Invalid URL: %q", p.URL)
	}
	date := now.UTC().Format("20060102T150405Z")
	day := date[:8]
	payload := encodeBytes(sum(sha256.New, p.Body), "hex")
	if a.Bool("unsignedPayload", false) {
		payload = "UNSIGNED-PAYLOAD"
	}
	p.setHeader("X-Amz-Date", date)
	if service == "s3" {
		p.setHeader("X-Amz-Content-Sha256", payload)
	}
	if t := expand(a.S("sessionToken")); t != "" {
		p.setHeader("X-Amz-Security-Token", t)
	}
	signed := map[string]string{"host": u.Host}
	for _, h := range p.Headers {
		k := strings.ToLower(h[0])
		if k == "host" || k == "content-type" || strings.HasPrefix(k, "x-amz-") {
			signed[k] = strings.Join(strings.Fields(h[1]), " ")
		}
	}
	names := make([]string, 0, len(signed))
	for k := range signed {
		names = append(names, k)
	}
	slices.Sort(names)
	var headers strings.Builder
	for _, n := range names {
		headers.WriteString(n + ":" + signed[n] + "\n")
	}
	segs := strings.Split(u.EscapedPath(), "/")
	for i, s := range segs {
		d, err := url.PathUnescape(s)
		if err != nil {
			d = s
		}
		if segs[i] = rfc3986(d); service != "s3" {
			segs[i] = rfc3986(segs[i])
		}
	}
	var query []string
	for _, part := range strings.Split(u.RawQuery, "&") {
		if part == "" {
			continue
		}
		k, v, _ := strings.Cut(part, "=")
		k, _ = url.QueryUnescape(k)
		v, _ = url.QueryUnescape(v)
		query = append(query, rfc3986(k)+"="+rfc3986(v))
	}
	slices.SortFunc(query, func(x, y string) int {
		xk, xv, _ := strings.Cut(x, "=")
		yk, yv, _ := strings.Cut(y, "=")
		if c := strings.Compare(xk, yk); c != 0 {
			return c
		}
		return strings.Compare(xv, yv)
	})
	names2 := strings.Join(names, ";")
	canonical := strings.Join([]string{p.Method, or(strings.Join(segs, "/"), "/"), strings.Join(query, "&"), headers.String(), names2, payload}, "\n")
	scope := day + "/" + region + "/" + service + "/aws4_request"
	toSign := strings.Join([]string{"AWS4-HMAC-SHA256", date, scope, encodeBytes(sum(sha256.New, []byte(canonical)), "hex")}, "\n")
	key := []byte("AWS4" + secret)
	for _, s := range []string{day, region, service, "aws4_request"} {
		key = mac(sha256.New, key, []byte(s))
	}
	sig := encodeBytes(mac(sha256.New, key, []byte(toSign)), "hex")
	p.setHeader("Authorization", "AWS4-HMAC-SHA256 Credential="+access+"/"+scope+", SignedHeaders="+names2+", Signature="+sig)
	p.Signing = &Signing{CanonicalRequest: canonical, StringToSign: toSign, Signature: sig}
	return nil
}

var authHeader = regexp.MustCompile(`(?i)^(proxy-)?authorization$|api[-_]?key|token|secret|passw|^x-auth`)

// IsAuthHeader reports whether a header carries credentials, judging by its name.
func IsAuthHeader(name string) bool { return authHeader.MatchString(name) }
