package engine

import (
	"context"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/dop251/goja"

	"apistorm/internal/model"
)

//go:embed pm.js
var pmSource string

var pmProgram = sync.OnceValue(func() *goja.Program { return goja.MustCompile("apistorm-pm.js", pmSource, false) })

// ScriptsEnabled is switched off by APISTORM_SCRIPTS=off.
var ScriptsEnabled = true

// Scopes are the variables a request can see. Scripts change them in place.
type Scopes struct {
	Local, Data, Env, Collection, Globals map[string]string
}

func NewScopes(env *model.Environment, col *model.Collection, globals []model.KV) *Scopes {
	s := &Scopes{Local: map[string]string{}, Data: map[string]string{}, Env: map[string]string{}, Collection: map[string]string{}, Globals: model.Vars(globals)}
	if env != nil {
		s.Env = model.Vars(env.Variables)
	}
	if col != nil {
		s.Collection = model.Vars(col.Variables)
	}
	return s
}

func (s *Scopes) layers() []map[string]string {
	return []map[string]string{s.Local, s.Data, s.Env, s.Collection, s.Globals}
}

func (s *Scopes) byName(n string) map[string]string {
	switch n {
	case "local":
		return s.Local
	case "env":
		return s.Env
	case "collection":
		return s.Collection
	case "globals":
		return s.Globals
	}
	return nil
}

// Changes records which stored variables a script set (true) or removed (false).
type Changes struct {
	Env, Collection, Globals map[string]bool
}

func NewChanges() *Changes {
	return &Changes{Env: map[string]bool{}, Collection: map[string]bool{}, Globals: map[string]bool{}}
}

func (c *Changes) note(scope, key string, set bool) {
	if c == nil {
		return
	}
	switch scope {
	case "env":
		c.Env[key] = set
	case "collection":
		c.Collection[key] = set
	case "globals":
		c.Globals[key] = set
	}
}

// ApplyChanges merges changes into a variable list and reports whether anything differs.
func ApplyChanges(list []model.KV, vals map[string]string, ch map[string]bool) ([]model.KV, bool) {
	changed := false
	for k, set := range ch {
		i := -1
		for j := range list {
			if list[j].Key == k {
				i = j
			}
		}
		switch {
		case set && i < 0:
			list, changed = append(list, model.Pair(k, vals[k])), true
		case set && (string(list[i].Value) != vals[k] || !on(list[i].Enabled)):
			list[i].Value, list[i].Enabled, changed = model.Text(vals[k]), model.Bool(true), true
		case !set && i >= 0:
			list, changed = append(list[:i:i], list[i+1:]...), true
		}
	}
	return list, changed
}

type Log struct {
	Level string `json:"level"`
	Text  string `json:"text"`
	At    int64  `json:"at"`
}

type ScriptResult struct {
	Source      string  `json:"source"` // collection or request
	Tests       []Check `json:"tests"`
	Logs        []Log   `json:"logs"`
	Error       string  `json:"error"`
	SkipRequest bool    `json:"skipRequest"`
	NextRequest string  `json:"nextRequest,omitempty"`
	HasNext     bool    `json:"hasNext,omitempty"`
}

type scriptRun struct {
	ctx            context.Context
	phase          string
	request        *model.Request // changed in place by pre-request scripts
	response       *Response
	scopes         *Scopes
	changes        *Changes
	iteration      int
	iterationCount int
	data           map[string]any // the data row with its original types
	expand         func(string) string
	send           func(*model.Request) *Response
	timeout        time.Duration
}

// Sandbox is one JavaScript machine. Scripts in it cannot reach files, the network or the process,
// except through pm.sendRequest. It must not be used by two goroutines at the same time.
type Sandbox struct {
	vm    *goja.Runtime
	api   map[string]goja.Callable
	cur   *scriptRun
	parse goja.Callable
	cache map[string]*program
}

type program struct {
	*goja.Program
	uses []bool // which of the arguments appear in the script
}

var scriptArgs = strings.Split("pm postman console require CryptoJS tests responseBody responseCode responseTime responseHeaders request environment globals data iteration btoa atob setTimeout clearTimeout sleep utils", " ")

func NewSandbox() *Sandbox {
	s := &Sandbox{vm: goja.New(), api: map[string]goja.Callable{}, cache: map[string]*program{}}
	s.parse, _ = goja.AssertFunction(s.vm.Get("JSON").ToObject(s.vm).Get("parse"))
	vm := s.vm
	vm.SetMaxCallStackSize(2000)
	native := vm.NewObject()
	def := func(name string, fn any) { _ = native.Set(name, fn) }
	fail := func(format string, a ...any) { panic(vm.NewGoError(fmt.Errorf(format, a...))) }
	value := func(m map[string]string, k string) goja.Value {
		if v, ok := m[k]; ok {
			return vm.ToValue(v)
		}
		return goja.Undefined()
	}
	def("uuid", model.UUID)
	def("random", func(n int) string {
		if n < 0 || n > 1<<20 {
			fail("cannot create %d random bytes", n)
		}
		return randomHex(n)
	})
	def("hash", func(alg, data string) string {
		h := hasher(alg)
		if h == nil {
			fail("unknown hash algorithm %s", alg)
		}
		b, _ := hex.DecodeString(data)
		return hex.EncodeToString(sum(h, b))
	})
	def("hmac", func(alg, key, data string) string {
		h := hasher(alg)
		if h == nil {
			fail("unknown hash algorithm %s", alg)
		}
		k, _ := hex.DecodeString(key)
		b, _ := hex.DecodeString(data)
		return hex.EncodeToString(mac(h, k, b))
	})
	def("encode", func(data, enc string) string {
		b, _ := hex.DecodeString(data)
		switch enc {
		case "utf8", "utf-8":
			return strings.ToValidUTF8(string(b), "\uFFFD")
		case "latin1", "binary":
			r := make([]rune, len(b))
			for i, c := range b {
				r[i] = rune(c)
			}
			return string(r)
		}
		return encodeBytes(b, enc)
	})
	def("decode", func(text, enc string) string {
		if enc == "latin1" || enc == "binary" {
			b := make([]byte, 0, len(text))
			for _, r := range text {
				b = append(b, byte(r))
			}
			return hex.EncodeToString(b)
		}
		return hex.EncodeToString(decodeBytes(text, enc))
	})
	def("get", func(scope, k string) goja.Value { return value(s.cur.scopes.byName(scope), k) })
	def("set", func(scope, k, v string) {
		if m := s.cur.scopes.byName(scope); m != nil {
			m[k] = v
			s.cur.changes.note(scope, k, true)
		}
	})
	def("unset", func(scope, k string) {
		delete(s.cur.scopes.byName(scope), k)
		s.cur.changes.note(scope, k, false)
	})
	def("all", func(scope string) *goja.Object {
		o := vm.NewObject()
		maps := []map[string]string{s.cur.scopes.byName(scope)}
		if scope == "" {
			sc := s.cur.scopes
			maps = []map[string]string{sc.Globals, sc.Collection, sc.Env, sc.Data, sc.Local}
		}
		for _, m := range maps {
			for k, v := range m {
				_ = o.Set(k, v)
			}
		}
		return o
	})
	def("lookup", func(k string) goja.Value {
		for _, l := range s.cur.scopes.layers() {
			if v, ok := l[k]; ok {
				return vm.ToValue(v)
			}
		}
		return goja.Undefined()
	})
	def("expand", func(t string) string { return s.cur.expand(t) })
	def("send", func(v goja.Value) goja.Value {
		raw, err := json.Marshal(v.Export())
		if err != nil {
			fail("pm.sendRequest: %v", err)
		}
		if s.cur.send == nil {
			fail("pm.sendRequest is not available here")
		}
		r, err := requestFromScript(raw)
		if err != nil {
			fail("pm.sendRequest: %v", err)
		}
		res := s.cur.send(r)
		out := scriptResponse(res)
		out["error"] = res.Err
		return s.toJS(out)
	})
	fn, err := vm.RunProgram(pmProgram())
	if err != nil {
		panic(err) // pm.js is part of the program and covered by tests
	}
	build, _ := goja.AssertFunction(fn)
	api, err := build(goja.Undefined(), native)
	if err != nil {
		panic(err)
	}
	for _, name := range []string{"start", "watch", "wait", "fire", "state", "result", "request"} {
		s.api[name], _ = goja.AssertFunction(api.ToObject(vm).Get(name))
	}
	return s
}

// toJS copies plain data into the sandbox as ordinary JavaScript objects.
func (s *Sandbox) toJS(v any) goja.Value {
	raw, err := json.Marshal(v)
	if err != nil {
		return goja.Undefined()
	}
	out, err := s.parse(goja.Undefined(), s.vm.ToValue(string(raw)))
	if err != nil {
		return goja.Undefined()
	}
	return out
}

func scriptResponse(r *Response) map[string]any {
	headers := r.Headers
	if headers == nil {
		headers = []Header{}
	}
	return map[string]any{"code": r.Status, "status": r.StatusText, "time": r.Timings.Total, "size": r.BytesIn, "headers": headers, "body": string(r.Body)}
}

func (s *Sandbox) program(code string) (*program, error) {
	if p := s.cache[code]; p != nil {
		return p, nil
	}
	p, err := goja.Compile("script.js", "(async function ("+strings.Join(scriptArgs, ", ")+") {"+code+"\n})", false)
	if err != nil {
		return nil, err
	}
	if len(s.cache) > 200 {
		clear(s.cache)
	}
	x := &program{Program: p}
	for _, n := range scriptArgs {
		x.uses = append(x.uses, strings.Contains(code, n))
	}
	s.cache[code] = x
	return x, nil
}

// run executes one script. Problems end up in the result, never as a panic.
func (s *Sandbox) run(code string, r *scriptRun) (res ScriptResult) {
	res = ScriptResult{Tests: []Check{}, Logs: []Log{}}
	if !ScriptsEnabled {
		res.Error = "Scripts are disabled on this server (APISTORM_SCRIPTS=off)"
		return res
	}
	if r.timeout <= 0 {
		r.timeout = 5 * time.Second
	}
	prog, err := s.program(code)
	if err != nil {
		res.Error = "SyntaxError: " + strings.TrimPrefix(err.Error(), "SyntaxError: ")
		return res
	}
	s.cur = r
	tooLong := fmt.Sprintf("Script did not finish within %d ms", r.timeout.Milliseconds())
	timer := time.AfterFunc(r.timeout, func() { s.vm.Interrupt(tooLong) })
	stop := context.AfterFunc(r.ctx, func() { s.vm.Interrupt("Request cancelled") })
	defer func() {
		timer.Stop()
		stop()
		s.vm.ClearInterrupt()
		if p := recover(); p != nil {
			res.Error = fmt.Sprintf("Script failed: %v", p)
		}
	}()
	deadline := time.Now().Add(r.timeout)
	und := goja.Undefined()

	object := func(m map[string]any) *goja.Object {
		o := s.vm.NewObject()
		for k, v := range m {
			_ = o.Set(k, v)
		}
		return o
	}
	input := object(map[string]any{"phase": r.phase, "name": r.request.Name, "id": r.request.ID, "iteration": r.iteration, "iterationCount": r.iterationCount})
	if len(r.data) > 0 {
		_ = input.Set("data", s.toJS(r.data))
	} else if len(r.scopes.Data) > 0 {
		_ = input.Set("data", s.toJS(r.scopes.Data))
	}
	if r.response != nil {
		x := scriptResponse(r.response)
		h, _ := json.Marshal(x["headers"])
		x["headers"] = string(h)
		_ = input.Set("response", object(x))
	}
	reqText, err := json.Marshal(r.request)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	err = func() error {
		env, err := s.api["start"](und, input, s.vm.ToValue(string(reqText)))
		if err != nil {
			return err
		}
		fnv, err := s.vm.RunProgram(prog.Program)
		if err != nil {
			return err
		}
		fn, _ := goja.AssertFunction(fnv)
		args := make([]goja.Value, len(scriptArgs))
		for i, n := range scriptArgs {
			if args[i] = und; prog.uses[i] {
				args[i] = env.ToObject(s.vm).Get(n)
			}
		}
		p, err := fn(und, args...)
		if err != nil {
			return err
		}
		if _, err = s.api["watch"](und, p); err != nil {
			return err
		}
		for {
			st, err := s.api["state"](und)
			if err != nil || st.String() == "done" {
				return err
			}
			w, err := s.api["wait"](und)
			if err != nil {
				return err
			}
			d := time.Duration(w.ToFloat() * float64(time.Millisecond))
			if d < 0 || time.Now().Add(d).After(deadline) {
				return errors.New(tooLong) // it waits for something that never happens
			}
			select {
			case <-time.After(d):
			case <-r.ctx.Done():
				return errors.New("Request cancelled")
			}
			if _, err = s.api["fire"](und); err != nil {
				return err
			}
		}
	}()
	timer.Stop()
	stop()
	s.vm.ClearInterrupt()

	// keep the logs and tests that were recorded before a failure
	if out, rerr := s.api["result"](und); rerr == nil {
		_ = json.Unmarshal([]byte(out.String()), &res)
	}
	if err != nil {
		var in *goja.InterruptedError
		if errors.As(err, &in) {
			res.Error = fmt.Sprint(in.Value())
		} else {
			res.Error = err.Error()
		}
	}
	if r.phase == "pre" && res.Error == "" {
		if out, err := s.api["request"](und); err != nil {
			res.Error = err.Error()
		} else if out.String() != "" {
			next := new(model.Request)
			if err := json.Unmarshal([]byte(out.String()), next); err != nil {
				res.Error = "The script left the request in a state that cannot be sent: " + err.Error()
			} else {
				*r.request = *next.Normalize()
			}
		}
	}
	return res
}

// requestFromScript understands the request formats of pm.sendRequest.
func requestFromScript(raw []byte) (*model.Request, error) {
	type pair struct {
		Key      string     `json:"key"`
		Value    model.Text `json:"value"`
		Disabled bool       `json:"disabled"`
	}
	var x struct {
		URL     string          `json:"url"`
		Method  string          `json:"method"`
		Header  json.RawMessage `json:"header"`
		Headers json.RawMessage `json:"headers"`
		Body    json.RawMessage `json:"body"`
	}
	if err := json.Unmarshal(raw, &x); err != nil {
		return nil, err
	}
	r := &model.Request{URL: x.URL, Method: x.Method, Auth: model.Auth{"type": "none"}}
	kvs := func(ps []pair) []model.KV {
		var out []model.KV
		for _, p := range ps {
			if !p.Disabled {
				out = append(out, model.Pair(p.Key, string(p.Value)))
			}
		}
		return out
	}
	for _, h := range []json.RawMessage{x.Header, x.Headers} {
		var list []pair
		var m map[string]model.Text
		if len(h) > 0 && json.Unmarshal(h, &list) == nil {
			r.Headers = append(r.Headers, kvs(list)...)
		} else if len(h) > 0 && json.Unmarshal(h, &m) == nil {
			for k, v := range m {
				r.Headers = append(r.Headers, model.Pair(k, string(v)))
			}
		}
	}
	hasType := false
	for _, h := range r.Headers {
		hasType = hasType || strings.EqualFold(h.Key, "content-type")
	}
	var b struct {
		Mode       string     `json:"mode"`
		Raw        model.Text `json:"raw"`
		URLEncoded []pair     `json:"urlencoded"`
		FormData   []pair     `json:"formdata"`
	}
	if len(x.Body) > 0 && string(x.Body) != "null" {
		if x.Body[0] == '"' {
			b.Mode = "raw"
			_ = json.Unmarshal(x.Body, &b.Raw)
		} else if err := json.Unmarshal(x.Body, &b); err != nil {
			return nil, errors.New("the body must be a string or a Postman body object")
		}
	}
	switch b.Mode {
	case "raw":
		r.Body.Mode, r.Body.Raw = "text", string(b.Raw)
		if t := strings.TrimSpace(r.Body.Raw); !hasType && (strings.HasPrefix(t, "{") || strings.HasPrefix(t, "[")) {
			r.Body.Mode = "json"
		}
	case "urlencoded":
		r.Body.Mode, r.Body.Form = "urlencoded", kvs(b.URLEncoded)
	case "formdata":
		r.Body.Mode, r.Body.Form = "formdata", kvs(b.FormData)
	}
	return r.Normalize(), nil
}

// IsText guesses whether a body can be shown as text.
func IsText(contentType string, b []byte) bool {
	ct := strings.ToLower(contentType)
	for _, t := range []string{"json", "xml", "text", "javascript", "html", "csv", "yaml", "x-www-form-urlencoded", "graphql"} {
		if strings.Contains(ct, t) {
			return true
		}
	}
	s := b[:min(len(b), 4096)]
	if strings.IndexByte(string(s), 0) >= 0 {
		return false
	}
	if len(s) == 4096 { // do not trip over a character cut in half
		for i := 0; i < 3 && len(s) > 0 && !utf8.Valid(s); i++ {
			s = s[:len(s)-1]
		}
	}
	return utf8.Valid(s)
}
