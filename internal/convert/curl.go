// Package convert reads and writes the formats of other tools: cURL, Postman, OpenAPI, HAR, k6.
package convert

import (
	"math"
	"net/url"
	"regexp"
	"strconv"
	"strings"

	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
)

var (
	cmdEscape  = regexp.MustCompile(`\^"|\^\r?\n`)
	cmdNewline = regexp.MustCompile(`\^\r?\n`)
	cmdCaret   = regexp.MustCompile(`\^(.)`)
	continued  = regexp.MustCompile("[\\\\`]\r?\n")
)

// tokenize splits a command line the way a shell does.
func tokenize(s string) ([]string, error) {
	if cmdEscape.MatchString(s) { // Chrome's "Copy as cURL (cmd)"
		s = cmdCaret.ReplaceAllString(cmdNewline.ReplaceAllString(s, " "), "$1")
	}
	s = continued.ReplaceAllString(s, " ")
	var out []string
	space := func(c byte) bool { return c == ' ' || c == '\t' || c == '\n' || c == '\r' }
	for i := 0; i < len(s); {
		if space(s[i]) {
			i++
			continue
		}
		var t strings.Builder
		for i < len(s) && !space(s[i]) {
			switch {
			case s[i] == '\'':
				j := strings.IndexByte(s[i+1:], '\'')
				if j < 0 {
					return nil, model.Errf(400, "Unterminated single quote in cURL command")
				}
				t.WriteString(s[i+1 : i+1+j])
				i += j + 2
			case s[i] == '$' && i+1 < len(s) && s[i+1] == '\'':
				for i += 2; i < len(s) && s[i] != '\''; {
					if s[i] != '\\' || i+1 >= len(s) {
						t.WriteByte(s[i])
						i++
						continue
					}
					n := s[i+1]
					if w := map[byte]int{'x': 2, 'u': 4}[n]; w > 0 && i+2+w <= len(s) {
						if v, err := strconv.ParseUint(s[i+2:i+2+w], 16, 32); err == nil {
							t.WriteRune(rune(v))
							i += 2 + w
							continue
						}
					}
					if k := strings.IndexByte("ntr0abefv", n); k >= 0 {
						n = "\n\t\r\x00\a\b\x1b\f\v"[k]
					}
					t.WriteByte(n)
					i += 2
				}
				i++
			case s[i] == '"':
				for i++; i < len(s) && s[i] != '"'; i++ {
					if s[i] == '\\' && i+1 < len(s) && strings.IndexByte("\"\\$`", s[i+1]) >= 0 {
						i++
					}
					t.WriteByte(s[i])
				}
				if i >= len(s) {
					return nil, model.Errf(400, "Unterminated double quote in cURL command")
				}
				i++
			case s[i] == '\\':
				if i+1 < len(s) {
					t.WriteByte(s[i+1])
				}
				i += 2
			default:
				t.WriteByte(s[i])
				i++
			}
		}
		out = append(out, t.String())
	}
	return out, nil
}

const valueShort = "XHdFuAbemoxTwErcKUyYzCQ"

var valueLong = map[string]bool{}

func init() {
	for _, n := range strings.Fields(`request header data data-raw data-binary data-ascii data-urlencode json form form-string user user-agent cookie referer max-time
		connect-timeout output proxy url url-query cert key cacert oauth2-bearer retry limit-rate resolve write-out upload-file range interface unix-socket cookie-jar config proxy-user
		aws-sigv4 request-target`) {
		valueLong[n] = true
	}
}

var formLike = regexp.MustCompile(`^[^=&\s{}\[\]]+=[^&]*(&[^=&\s]+=[^&]*)*$`)

func unescape(s string) string {
	if d, err := url.QueryUnescape(s); err == nil {
		return d
	}
	return s
}

func splitPairs(qs string) []model.KV {
	out := []model.KV{}
	for _, p := range strings.Split(qs, "&") {
		if p != "" {
			k, v, _ := strings.Cut(p, "=")
			out = append(out, model.Pair(unescape(k), unescape(v)))
		}
	}
	return out
}

func baseName(p string) string {
	return p[strings.LastIndexAny(p, `/\`)+1:]
}

func headerIndex(h []model.KV, name string) int {
	for i := range h {
		if strings.EqualFold(h[i].Key, name) {
			return i
		}
	}
	return -1
}

func isCurl(s string) bool {
	s = strings.ToLower(s)
	return s == "curl" || s == "curl.exe"
}

// ParseCurl reads one cURL command.
func ParseCurl(cmd string) (*model.Request, error) {
	t, err := tokenize(strings.TrimSpace(cmd))
	if err != nil {
		return nil, err
	}
	if len(t) == 0 || !isCurl(baseName(t[0])) {
		return nil, model.Errf(400, `Not a cURL command (must start with "curl")`)
	}
	r := model.NewRequest()
	r.Auth = model.Auth{"type": "none"}
	var method, target, user string
	var hasURL, hasUser, get, head, jsonMode bool
	var data, notes []string
	var form []model.KV
	header := func(k, v string) { r.Headers = append(r.Headers, model.Pair(k, v)) }
	fromFile := func(v string) {
		if strings.HasPrefix(v, "@") {
			notes = append(notes, "Body was read from file "+v[1:]+"; paste its content manually.")
		}
	}
	take := func(name, v string) {
		switch name {
		case "X", "request":
			method = strings.ToUpper(v)
		case "H", "header":
			if k, val, ok := strings.Cut(v, ":"); ok && k != "" {
				header(strings.TrimSpace(k), strings.TrimSpace(val))
			} else if strings.HasSuffix(v, ";") {
				header(strings.TrimSuffix(v, ";"), "")
			}
		case "d", "data", "data-ascii":
			fromFile(v)
			data = append(data, strings.NewReplacer("\r", "", "\n", "").Replace(v))
		case "data-raw":
			data = append(data, v)
		case "data-binary":
			fromFile(v)
			data = append(data, v)
		case "json":
			data, jsonMode = append(data, v), true
		case "data-urlencode":
			if k, val, ok := strings.Cut(v, "="); ok && k != "" {
				data = append(data, k+"="+url.QueryEscape(val))
			} else {
				data = append(data, url.QueryEscape(strings.TrimPrefix(v, "=")))
			}
		case "F", "form", "form-string":
			k, val, _ := strings.Cut(v, "=")
			if name != "form-string" && strings.HasPrefix(val, "@") {
				file, _, _ := strings.Cut(val[1:], ";")
				form = append(form, model.KV{Key: k, Type: "file", FileName: baseName(file), Enabled: model.Bool(true)})
				notes = append(notes, `Form field "`+k+`" referenced a file; re-attach it in the Body tab.`)
				return
			}
			f := model.Pair(k, strings.TrimSuffix(strings.TrimPrefix(val, `"`), `"`))
			f.Type = "text"
			form = append(form, f)
		case "u", "user":
			user, hasUser = v, true
		case "A", "user-agent":
			header("User-Agent", v)
		case "b", "cookie":
			header("Cookie", v)
		case "e", "referer":
			header("Referer", v)
		case "m", "max-time":
			if s, err := strconv.ParseFloat(v, 64); err == nil && s > 0 && s < 1e6 {
				r.Settings.TimeoutMs = int(math.Round(s * 1000))
			}
		case "url":
			target, hasURL = v, true
		case "url-query":
			r.Params = append(r.Params, splitPairs(v)...)
		case "oauth2-bearer":
			header("Authorization", "Bearer "+v)
		}
	}
	next := func(i *int) string {
		if *i++; *i < len(t) {
			return t[*i]
		}
		return ""
	}
	flag := func(f string) {
		switch f {
		case "k", "insecure":
			r.Settings.Insecure = true
		case "G", "get":
			get = true
		case "I", "head":
			head = true
		case "http1.1":
			r.Settings.HTTPVersion = "1.1"
		}
	}
	for i := 1; i < len(t); i++ {
		tok := t[i]
		switch {
		case strings.HasPrefix(tok, "--"):
			if valueLong[tok[2:]] {
				take(tok[2:], next(&i))
			} else {
				flag(tok[2:])
			}
		case strings.HasPrefix(tok, "-") && len(tok) > 1:
			for j := 1; j < len(tok); j++ {
				if strings.IndexByte(valueShort, tok[j]) >= 0 {
					v := tok[j+1:]
					if v == "" {
						v = next(&i)
					}
					take(tok[j:j+1], v)
					break
				}
				flag(tok[j : j+1])
			}
		case !hasURL:
			target, hasURL = tok, true
		}
	}
	if target == "" {
		return nil, model.Errf(400, "No URL found in cURL command")
	}
	body := strings.Join(data, "&")
	if get && body != "" {
		sep := "?"
		if strings.Contains(target, "?") {
			sep = "&"
		}
		target, body = target+sep+body, ""
	}
	if base, qs, ok := strings.Cut(target, "?"); ok {
		qs, _, _ = strings.Cut(qs, "#")
		target, r.Params = base, append(splitPairs(qs), r.Params...)
	}
	r.URL = target
	switch {
	case method != "":
		r.Method = method
	case head:
		r.Method = "HEAD"
	case body != "" || form != nil:
		r.Method = "POST"
	}

	drop := func(i int) { r.Headers = append(r.Headers[:i:i], r.Headers[i+1:]...) }
	if a := headerIndex(r.Headers, "authorization"); hasUser {
		u, p, _ := strings.Cut(user, ":")
		r.Auth = model.Auth{"type": "basic", "username": u, "password": p}
	} else if a >= 0 && len(r.Headers[a].Value) > 7 && strings.EqualFold(string(r.Headers[a].Value[:7]), "bearer ") {
		r.Auth = model.Auth{"type": "bearer", "token": strings.TrimSpace(string(r.Headers[a].Value[7:]))}
		drop(a)
	}

	cti := headerIndex(r.Headers, "content-type")
	ct := ""
	if cti >= 0 {
		ct = strings.ToLower(string(r.Headers[cti].Value))
	}
	trimmed := strings.TrimSpace(body)
	switch {
	case form != nil:
		r.Body.Mode, r.Body.Form = "formdata", form
		if strings.Contains(ct, "multipart") {
			drop(cti)
		}
	case body == "":
	case jsonMode || strings.Contains(ct, "json") || ct == "" && (strings.HasPrefix(trimmed, "{") || strings.HasPrefix(trimmed, "[")):
		r.Body.Mode, r.Body.Raw = "json", body
		if v, err := ojson.Parse([]byte(body)); err == nil {
			r.Body.Raw = ojson.Pretty(v)
		}
		if ct == "application/json" {
			drop(cti)
		}
		if jsonMode && headerIndex(r.Headers, "accept") < 0 {
			header("Accept", "application/json")
		}
	case (ct == "" || strings.Contains(ct, "x-www-form-urlencoded")) && formLike.MatchString(body) && !strings.ContainsAny(body, "\r\n"):
		r.Body.Mode, r.Body.Form = "urlencoded", splitPairs(body)
		if cti >= 0 {
			drop(cti)
		}
	case strings.Contains(ct, "xml"):
		r.Body.Mode, r.Body.Raw = "xml", body
	default:
		r.Body.Mode, r.Body.Raw = "text", body
		if ct == "" { // what curl itself sends
			header("Content-Type", "application/x-www-form-urlencoded")
		}
	}
	path := r.URL
	if _, rest, ok := strings.Cut(path, "://"); ok {
		path = rest
	}
	if i := strings.IndexByte(path, '/'); i >= 0 && len(path) > i+1 {
		path = path[i:]
	} else {
		path = r.URL
	}
	r.Name = short(r.Method+" "+path, 80)
	r.Description = strings.Join(notes, "\n")
	return r, nil
}

func short(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

var curlStart = regexp.MustCompile(`(?i)(^|\n)[ \t]*curl(?:\.exe)?\s`)

// SplitCurls separates several commands in one text.
func SplitCurls(text string) []string {
	src := strings.ReplaceAll(text, "\r\n", "\n")
	var starts []int
	for _, m := range curlStart.FindAllStringIndex(src, -1) {
		before := strings.TrimRight(src[:m[0]], " \t\n")
		if before != "" && strings.ContainsAny(before[len(before)-1:], "\\^`") {
			continue // a continuation line that happens to start with "curl"
		}
		starts = append(starts, m[0])
	}
	var out []string
	for i, s := range starts {
		end := len(src)
		if i+1 < len(starts) {
			end = starts[i+1]
		}
		out = append(out, strings.TrimSpace(src[s:end]))
	}
	return out
}

var plainWord = regexp.MustCompile(`^[\w@%+=:,./-]+$`)

func quoteBash(s string) string {
	if plainWord.MatchString(s) {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// ToCurl writes a command for bash or, with cmd, for the Windows command prompt.
func ToCurl(p *engine.Prepared, cmd, insecure bool) string {
	q, sep := quoteBash, " \\\n  "
	if cmd {
		q = func(s string) string { return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"` }
		sep = " ^\n  "
	}
	parts := []string{"curl"}
	if p.Method != "GET" || len(p.Body) > 0 {
		parts = append(parts, "-X "+p.Method)
	}
	parts = append(parts, q(p.URL))
	for _, h := range p.Headers {
		if !strings.EqualFold(h[0], "content-length") {
			parts = append(parts, "-H "+q(h[0]+": "+h[1]))
		}
	}
	if p.HasBasic {
		parts = append(parts, "-u "+q(p.BasicUser+":"+p.BasicPass))
	}
	switch {
	case p.FormFields != nil:
		for _, f := range p.FormFields {
			v := f.Key + "=" + string(f.Value)
			if f.Type == "file" {
				v = f.Key + "=@" + fileName(f)
			}
			parts = append(parts, "-F "+q(v))
		}
	case len(p.Body) > 0 && strings.Contains(strings.ToLower(p.Header("content-type")), "multipart/form-data"):
		parts = append(parts, "--data-binary "+q("@body.bin"))
	case len(p.Body) > 0:
		parts = append(parts, "--data-raw "+q(string(p.Body)))
	}
	if insecure {
		parts = append(parts, "-k")
	}
	return strings.Join(parts, sep)
}

func fileName(f model.KV) string {
	if f.FileName == "" {
		return "file"
	}
	return f.FileName
}
