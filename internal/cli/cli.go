// Package cli runs tests from a terminal or a CI job. It is a client of the server: of a shared one (--server),
// or of a private one inside this process. The results are therefore the same as in the page.
package cli

import (
	"bytes"
	"cmp"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"apistorm/internal/convert"
	"apistorm/internal/engine"
	"apistorm/internal/load"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/server"
	"apistorm/internal/suite"
	"apistorm/internal/tmpl"
)

const Help = `
Tests from the terminal or a CI job:
  apistorm send    <url | curl command | file> [-X METHOD] [-H "k: v"] [-d body|@file] [-i] [-o file]
  apistorm test    [file] [--suite NAME] [--collection NAME] [--target NAME ...] [--host NAME=URL ...]
  apistorm compare <url | curl command | file> --host qa=https://qa.example.com --host live=https://example.com
  apistorm run     [file] [--curl "..." | --url URL | --collection NAME | --preset NAME] load options
  apistorm convert <file> --to openapi|openapi-yaml|postman|apistorm|apistorm-yaml|curl|k6 [-o file]

What to send:
  file                    cURL, Postman, OpenAPI (JSON, YAML), HAR or ApiStorm file; - reads the standard input
  --collection, --suite, --preset NAME   saved in the workspace; --request NAME picks requests (repeatable)
  --env FILE|NAME         environment;  --var key=value  wins over everything (repeatable)
  --target NAME           saved host or version;  --host NAME=URL  one that is not saved (both repeatable)
  --data-file rows.csv    one round per row; its columns are variables

Where it runs:
  --server URL --token T  on a shared ApiStorm (APISTORM_SERVER, APISTORM_TOKEN); the results are kept there
  --data-dir DIR, --instance NAME   with the workspace of this computer, while its server is not running
  otherwise               in this process, and nothing is kept
  --yes                   confirms sending to targets marked as production

Load options (run):
  --tps N --duration 30s --ramp 10s        fixed rate            --stages "30s:10,1m:100"   changing rate
  --vus N [--iterations N] [--rate-limit N]  virtual users        --think 100ms --jitter 50ms
  --max-in-flight N --saturation drop|queue  --timeout 10s --no-keepalive --no-redirects --insecure --data-random
  --threshold "p95<500" (repeatable), --fail-on-error, --abort-error-rate 50
  --track-callbacks [--callback-timeout 30s] [--cb-port N] [--cb-host IP] [--cb-base URL]

Test options (test, compare):
  --baseline NAME         the others are compared with this one (compare: the first)
  --ignore PATH           ignore a field, for example $.id (repeatable);  --noise off|safe|all
  --stop-on-fail, --delay 200ms

Reports: --report out.html  --junit out.xml  --json out.json  --csv out.csv (run)  --quiet

Exit codes: 0 passed, 1 failed, 2 wrong command or setup.
`

var Commands = []string{"send", "test", "compare", "run", "convert"}

type app struct {
	*args
	cmd      string
	base     string
	token    string
	out, err io.Writer
	ctx      context.Context
	stop     <-chan os.Signal
	data     *workspace
}

// Run executes a command and returns the exit code. dir is the data folder of an instance name.
func Run(cmd string, argv []string, cfg server.Config, dir func(instance string) (string, error), stop <-chan os.Signal, stdout, stderr io.Writer) int {
	a, err := parseArgs(argv)
	if err == nil && a.has("help") {
		fmt.Fprint(stdout, Help)
		return 0
	}
	code := 2
	if err == nil {
		x := &app{args: a, cmd: cmd, out: stdout, err: stderr, ctx: context.Background(), stop: stop}
		code, err = x.run(cfg, dir)
	}
	if err != nil {
		fmt.Fprintln(stderr, "apistorm: "+err.Error())
		var u *UsageError
		if errors.As(err, &u) {
			fmt.Fprintln(stderr, "See: apistorm help")
		}
		return 2
	}
	return code
}

func (a *app) run(cfg server.Config, dir func(string) (string, error)) (int, error) {
	if a.cmd == "convert" {
		return a.convert()
	}
	done, err := a.connect(cfg, dir)
	if err != nil {
		return 2, err
	}
	defer done()
	switch a.cmd {
	case "send":
		return a.send()
	case "run":
		return a.load()
	}
	return a.test()
}

// connect uses the shared server, or starts a private one.
func (a *app) connect(cfg server.Config, dir func(string) (string, error)) (func(), error) {
	first := func(name, variable string) string {
		if a.has(name) {
			return a.get(name)
		}
		return os.Getenv(variable)
	}
	local := a.has("data-dir") || a.has("instance")
	if s := first("server", "APISTORM_SERVER"); s != "" && !local {
		u, err := url.Parse(s)
		if err != nil || u.Host == "" || u.Scheme != "http" && u.Scheme != "https" {
			return nil, bad("--server needs an address such as https://apistorm.example.com")
		}
		for _, n := range []string{"cb-port", "cb-host", "cb-base"} {
			if a.has(n) {
				return nil, bad("--%s has no effect with --server: callbacks arrive at the shared server", n)
			}
		}
		a.base, a.token = strings.TrimSuffix(s, "/"), first("token", "APISTORM_TOKEN")
		return func() {}, nil
	}
	if a.has("server") {
		return nil, bad("Use either --server or --data-dir")
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key)
	cfg.Headless, cfg.Key, cfg.Host, cfg.Port, cfg.CBPort, cfg.CBHost = true, base64.RawURLEncoding.EncodeToString(key), "127.0.0.1", 0, 0, "127.0.0.1"
	cfg.User, cfg.Password, cfg.CallbackBase, cfg.PublicURL = "", "", a.get("cb-base"), ""
	if a.has("cb-host") {
		cfg.CBHost = a.get("cb-host")
	}
	if a.has("cb-port") {
		if _, err := fmt.Sscanf(a.get("cb-port"), "%d", &cfg.CBPort); err != nil || cfg.CBPort < 0 || cfg.CBPort > 65535 {
			return nil, bad("%q is not a port", a.get("cb-port"))
		}
	}
	cfg.Log = func(m string) { fmt.Fprintln(a.err, m) }
	remove := func() {}
	envName := a.has("env")
	if envName {
		_, err := os.Stat(a.get("env"))
		envName = err != nil
	}
	if local || a.has("save") || a.has("collection") && len(a.pos) == 0 || a.has("preset") || a.has("suite") || a.has("target") || envName {
		var err error
		if cfg.DataDir = a.get("data-dir"); cfg.DataDir == "" {
			if cfg.DataDir, err = dir(a.get("instance")); err != nil {
				return nil, err
			}
		}
		if cfg.DataDir, err = filepath.Abs(cfg.DataDir); err != nil {
			return nil, err
		}
		if _, err := os.Stat(cfg.DataDir); err != nil && !a.has("save") {
			return nil, bad("There is no workspace in %s", cfg.DataDir)
		}
	} else {
		d, err := os.MkdirTemp("", "apistorm-")
		if err != nil {
			return nil, err
		}
		cfg.DataDir, cfg.Secret = d, ""
		remove = func() { _ = os.RemoveAll(d) }
	}
	s, err := server.Start(cfg)
	if err != nil {
		remove()
		return nil, fmt.Errorf("%w. When ApiStorm is running, use it with --server http://localhost:7070", err)
	}
	a.base, a.token = "http://"+s.Addr(), cfg.Key
	return func() { s.Close(); remove() }, nil
}

/* ------------------------------------------------------------- client */

type refused struct {
	status  int
	Msg     string `json:"error"`
	Confirm []struct{ ID, Name string }
}

func (e *refused) Error() string { return e.Msg }

func (a *app) call(method, path string, in, out any) error {
	var rd io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	r, err := http.NewRequestWithContext(a.ctx, method, a.base+path, rd)
	if err != nil {
		return err
	}
	if in != nil {
		r.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		r.Header.Set("Authorization", "Bearer "+a.token)
	}
	res, err := http.DefaultClient.Do(r)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	b, err := io.ReadAll(res.Body)
	if err != nil {
		return err
	}
	if res.StatusCode >= 400 {
		e := &refused{status: res.StatusCode}
		if json.Unmarshal(b, e) != nil || e.Msg == "" {
			e.Msg = fmt.Sprintf("%s answered %s", a.base, res.Status)
		}
		if e.status == 401 {
			e.Msg += " (use --token or APISTORM_TOKEN; tokens are created in the page under your name)"
		}
		return e
	}
	switch x := out.(type) {
	case nil:
		return nil
	case *[]byte:
		*x = b
		return nil
	}
	return json.Unmarshal(b, out)
}

// start sends body and confirms production targets when the user said --yes.
func (a *app) start(path string, body map[string]any, out any) error {
	err := a.call("POST", path, body, out)
	var e *refused
	if !errors.As(err, &e) || len(e.Confirm) == 0 {
		return err
	}
	var ids, names []string
	for _, x := range e.Confirm {
		ids, names = append(ids, x.ID), append(names, x.Name)
	}
	if !a.has("yes") {
		return fmt.Errorf("%s is marked as production. Add --yes to send there", strings.Join(names, ", "))
	}
	body["confirmed"] = ids
	return a.call("POST", path, body, out)
}

type workspace struct {
	Collections  []*model.Collection
	Environments []*model.Environment
	Presets      []*server.Preset
}

func (a *app) workspace() (*workspace, error) {
	if a.data == nil {
		w := &workspace{}
		if err := a.call("GET", "/api/workspace", nil, w); err != nil {
			return nil, err
		}
		a.data = w
	}
	return a.data, nil
}

// find looks for an id, then for a name, then ignores upper and lower case.
func find[T any](what, key string, l []T, id, name func(T) string) (T, error) {
	for _, fits := range []func(T) bool{func(x T) bool { return id(x) == key }, func(x T) bool { return name(x) == key }, func(x T) bool { return strings.EqualFold(name(x), key) }} {
		if i := slices.IndexFunc(l, fits); i >= 0 {
			return l[i], nil
		}
	}
	var zero T
	var all []string
	for _, x := range l {
		all = append(all, name(x))
	}
	if len(all) == 0 {
		return zero, bad("%s %q was not found, there are none", what, key)
	}
	return zero, bad("%s %q was not found. There are: %s", what, key, strings.Join(all, ", "))
}

/* ------------------------------------------------------ what to send */

func readInput(file string) (*convert.Imported, error) {
	var b []byte
	var err error
	if file == "-" {
		b, err = io.ReadAll(os.Stdin)
	} else {
		b, err = os.ReadFile(file)
	}
	if err != nil {
		return nil, bad("%v", err)
	}
	in, err := convert.Detect(string(b), file)
	if err != nil {
		return nil, bad("%v", err)
	}
	for _, e := range in.Errors {
		return nil, bad("%s: %s", file, e)
	}
	return in, nil
}

var isCurl = regexp.MustCompile(`(?i)^\s*curl(\.exe)?\s`)

func (a *app) requestOf(u string) (*model.Request, error) {
	r := &model.Request{Method: strings.ToUpper(a.get("method")), URL: u}
	if d := a.get("data"); a.has("data") {
		if r.Method == "" {
			r.Method = "POST"
		}
		if strings.HasPrefix(d, "@") {
			b, err := os.ReadFile(d[1:])
			if err != nil {
				return nil, bad("%v", err)
			}
			d = string(b)
		}
		r.Body = model.Body{Mode: "text", Raw: d}
		if t := strings.TrimSpace(d); t != "" && (t[0] == '{' || t[0] == '[') {
			r.Body.Mode = "json"
		}
	}
	if r.Method == "" {
		r.Method = "GET"
	}
	r.Name = r.Method + " " + u
	return r, nil
}

func (a *app) polish(r *model.Request) error {
	if a.has("method") {
		r.Method = strings.ToUpper(a.get("method"))
	}
	for _, h := range a.m["header"] {
		k, v, found := strings.Cut(h, ":")
		if !found || strings.TrimSpace(k) == "" {
			return bad("The header %q must look like \"Name: value\"", h)
		}
		r.Headers = append(r.Headers, model.Pair(strings.TrimSpace(k), strings.TrimSpace(v)))
	}
	r.Settings.Insecure = r.Settings.Insecure || a.has("insecure")
	r.Normalize()
	return nil
}

// source finds the requests: a single one, or a collection with the ids of the chosen ones. saved says that the server knows the collection.
func (a *app) source() (req *model.Request, col *model.Collection, ids []string, saved bool, err error) {
	what := ""
	switch {
	case len(a.pos) > 1:
		return nil, nil, nil, false, bad("Unexpected %q. Put names with spaces in quotes", a.pos[1])
	case len(a.pos) == 1:
		what = a.pos[0]
	case a.has("curl"):
		what = a.get("curl")
	case a.has("url"):
		what = a.get("url")
	}
	_, statErr := os.Stat(what)
	switch {
	case isCurl.MatchString(what):
		if req, err = convert.ParseCurl(what); err != nil {
			return nil, nil, nil, false, bad("%v", err)
		}
	case what == "-" || what != "" && statErr == nil:
		in, err := readInput(what)
		if err != nil {
			return nil, nil, nil, false, err
		}
		switch in.Kind {
		case "request":
			req = in.Request
		case "collection":
			col = in.Collection
		case "workspace":
			if !a.has("collection") {
				return nil, nil, nil, false, bad("This is a workspace: choose a collection with --collection NAME")
			}
			if col, err = find("The collection", a.get("collection"), in.Workspace.Collections, colID, colName); err != nil {
				return nil, nil, nil, false, err
			}
		default:
			return nil, nil, nil, false, bad("%s contains an %s, not requests", what, in.Kind)
		}
		if col != nil {
			col.FreshIDs()
		}
	case strings.Contains(what, "://") || strings.HasPrefix(what, "{{") || a.has("url") && what != "" || strings.HasPrefix(what, "localhost"):
		if req, err = a.requestOf(what); err != nil {
			return nil, nil, nil, false, err
		}
	case what != "":
		return nil, nil, nil, false, bad("%q is neither a file nor an address starting with http://", what)
	case a.has("collection"):
		w, err := a.workspace()
		if err != nil {
			return nil, nil, nil, false, err
		}
		if col, err = find("The collection", a.get("collection"), w.Collections, colID, colName); err != nil {
			return nil, nil, nil, false, err
		}
		saved = true
	default:
		return nil, nil, nil, false, bad("Say what to send: a file, an address, a cURL command or --collection NAME")
	}
	if req != nil {
		return req, nil, nil, false, a.polish(req)
	}
	for _, k := range a.m["request"] {
		r, err := find("The request", k, col.Requests, func(r *model.Request) string { return r.ID }, func(r *model.Request) string { return r.Name })
		if err != nil {
			return nil, nil, nil, false, err
		}
		ids = append(ids, r.ID)
	}
	if len(col.Requests) == 0 {
		return nil, nil, nil, false, bad("The collection %q has no requests", col.Name)
	}
	return nil, col, ids, saved, nil
}

func colID(c *model.Collection) string   { return c.ID }
func colName(c *model.Collection) string { return c.Name }

// surroundings adds the environment, variables and hosts to a body.
func (a *app) surroundings(b map[string]any) error {
	vars := map[string]string{}
	if e := a.get("env"); e != "" {
		if _, err := os.Stat(e); err == nil {
			in, err := readInput(e)
			if err != nil {
				return err
			}
			if in.Kind != "environment" {
				return bad("%s is not an environment", e)
			}
			for _, k := range model.Enabled(in.Environment.Variables) {
				vars[k.Key] = string(k.Value)
			}
		} else {
			w, err := a.workspace()
			if err != nil {
				return err
			}
			x, err := find("The environment", e, w.Environments, func(e *model.Environment) string { return e.ID }, func(e *model.Environment) string { return e.Name })
			if err != nil {
				return err
			}
			b["environmentId"] = x.ID
		}
	}
	for _, v := range a.m["var"] {
		k, val, found := strings.Cut(v, "=")
		if !found || k == "" {
			return bad("--var needs key=value, not %q", v)
		}
		vars[k] = val
	}
	if len(vars) > 0 {
		b["variables"] = vars
	}
	if len(a.m["target"]) > 0 {
		var all []*suite.Target
		if err := a.call("GET", "/api/targets", nil, &all); err != nil {
			return err
		}
		ids := []string{}
		for _, k := range a.m["target"] {
			t, err := find("The target", k, all, func(t *suite.Target) string { return t.ID }, func(t *suite.Target) string { return t.Name })
			if err != nil {
				return err
			}
			ids = append(ids, t.ID)
		}
		b["targetIds"] = ids
	}
	var hosts []map[string]any
	for _, v := range a.m["host"] {
		name, u, found := strings.Cut(v, "=")
		if !found || strings.Contains(name, "://") {
			name, u = "", v
		}
		if !strings.Contains(u, "://") {
			return bad("--host needs name=https://address, not %q", v)
		}
		hosts = append(hosts, map[string]any{"name": name, "url": u, "insecure": a.has("insecure")})
	}
	if len(hosts) > 0 {
		b["hosts"] = hosts
	}
	return nil
}

/* --------------------------------------------------------------- send */

func (a *app) send() (int, error) {
	req, col, ids, saved, err := a.source()
	if err != nil {
		return 2, err
	}
	b := map[string]any{}
	if col != nil {
		if req = col.Requests[0]; len(ids) > 0 {
			req = col.Request(ids[0])
		}
		if len(ids) > 1 || len(ids) == 0 && len(col.Requests) > 1 {
			return 2, bad("Choose one request with --request NAME, or use \"apistorm test\" to send all")
		}
		if err := a.polish(req); err != nil {
			return 2, err
		}
		if b["collectionId"] = col.ID; !saved {
			b["collection"] = col
		}
	}
	if a.has("timeout") {
		sec, err := seconds("timeout", a.get("timeout"))
		if err != nil {
			return 2, err
		}
		req.Settings.TimeoutMs = int(sec * 1000)
	}
	if a.has("no-redirects") {
		req.Settings.FollowRedirects = model.Bool(false)
	}
	b["request"] = req
	if err := a.surroundings(b); err != nil {
		return 2, err
	}
	if b["targetIds"] != nil || b["hosts"] != nil {
		return 2, bad("Use \"apistorm compare\" to send to several hosts")
	}
	var r struct {
		Skipped  bool
		Prepared *struct {
			Method, URL string
			Headers     []engine.Header
			Body        any
		}
		Response struct {
			Status                                int
			StatusText, Error, Body, BodyEncoding string
			ContentType                           string
			Headers                               []engine.Header
			Size                                  int64
			Timings                               struct{ Total float64 }
		}
		Assertions []engine.Check
		Scripts    engine.ScriptResults
	}
	if err := a.call("POST", "/api/send", b, &r); err != nil {
		return 2, err
	}
	for _, s := range slices.Concat(r.Scripts.Pre, r.Scripts.Post) {
		for _, l := range s.Logs {
			fmt.Fprintln(a.err, "[script] "+l.Text)
		}
	}
	if p := r.Prepared; p != nil && a.has("verbose") {
		fmt.Fprintf(a.err, "> %s %s\n", p.Method, p.URL)
		for _, h := range p.Headers {
			fmt.Fprintf(a.err, "> %s: %s\n", h[0], h[1])
		}
	}
	if r.Skipped {
		fmt.Fprintln(a.err, "A script skipped the request")
		return 0, nil
	}
	res := r.Response
	if res.Error != "" {
		fmt.Fprintln(a.err, "✖ "+res.Error)
		return 1, nil
	}
	if !a.has("quiet") {
		fmt.Fprintf(a.err, "%d %s  %s  %d bytes\n", res.Status, res.StatusText, ms(&res.Timings.Total), res.Size)
	}
	if a.has("include") {
		for _, h := range res.Headers {
			fmt.Fprintf(a.out, "%s: %s\n", h[0], h[1])
		}
		fmt.Fprintln(a.out)
	}
	data := []byte(res.Body)
	if res.BodyEncoding == "base64" {
		if data, err = base64.StdEncoding.DecodeString(res.Body); err != nil {
			return 2, err
		}
	}
	if a.has("out") {
		if err := os.WriteFile(a.get("out"), data, 0o644); err != nil {
			return 2, err
		}
	} else {
		if v, err := ojson.Parse(data); err == nil && strings.Contains(res.ContentType, "json") {
			data = []byte(ojson.Pretty(v))
		}
		_, _ = a.out.Write(data)
		if len(data) > 0 && data[len(data)-1] != '\n' && res.BodyEncoding != "base64" {
			fmt.Fprintln(a.out)
		}
	}
	good := res.Status < 400 || len(r.Assertions) > 0 // checks decide when there are some
	for _, c := range r.Assertions {
		mark, more := "✔ ", ""
		if c.Skipped {
			mark = "- "
		} else if !c.Pass {
			if good, mark, more = false, "✖ ", c.Error; more == "" {
				more = fmt.Sprintf("actual: %v", c.Actual)
			}
			more = " (" + more + ")"
		}
		fmt.Fprintln(a.err, mark+c.Name+more)
	}
	if good {
		return 0, nil
	}
	return 1, nil
}

/* ------------------------------------------------------ test, compare */

// wait asks for a result until it is finished. The first interrupt stops the test, the second one ends the program.
func (a *app) wait(every time.Duration, stopPath []string, poll func() (bool, error)) error {
	t := time.NewTicker(every)
	defer t.Stop()
	stops := 0
	for {
		done, err := poll()
		if done || err != nil {
			return err
		}
		select {
		case <-a.stop:
			if stops++; stops > 2 {
				return errors.New("interrupted")
			}
			fmt.Fprintln(a.err, "\nStopping...")
			for _, p := range stopPath {
				_ = a.call("POST", p, nil, nil)
			}
		case <-t.C:
		}
	}
}

// export writes the reports the user asked for.
func (a *app) export(path, suffix string, formats ...string) error {
	for _, f := range formats {
		name := f
		if f == "html" {
			name = "report"
		}
		file := a.get(name)
		if file == "" {
			continue
		}
		if suffix != "" {
			ext := filepath.Ext(file)
			file = strings.TrimSuffix(file, ext) + "-" + suffix + ext
		}
		var b []byte
		if err := a.call("GET", path+"/export?format="+f, nil, &b); err != nil {
			return err
		}
		if err := os.WriteFile(file, b, 0o644); err != nil {
			return err
		}
		if !a.has("quiet") {
			fmt.Fprintln(a.out, "Report: "+file)
		}
	}
	return nil
}

func (a *app) test() (int, error) {
	b := map[string]any{}
	if a.has("suite") {
		if len(a.pos) > 0 || a.has("collection") {
			return 2, bad("Use either --suite or a file or collection")
		}
		for _, n := range []string{"target", "host", "baseline", "request", "ignore", "data-file"} {
			if a.has(n) {
				return 2, bad("--%s cannot be combined with --suite: the test defines it", n)
			}
		}
		var all []*server.Suite
		if err := a.call("GET", "/api/suites", nil, &all); err != nil {
			return 2, err
		}
		s, err := find("The test", a.get("suite"), all, func(s *server.Suite) string { return s.ID }, func(s *server.Suite) string { return s.Name })
		if err != nil {
			return 2, err
		}
		b["suiteId"] = s.ID
	} else {
		req, col, ids, saved, err := a.source()
		if err != nil {
			return 2, err
		}
		if req != nil {
			b["request"] = req
		} else {
			b["requests"] = ids
			if b["collectionId"] = col.ID; !saved {
				b["collection"] = col
			}
		}
	}
	if err := a.surroundings(b); err != nil {
		return 2, err
	}
	targets := len(a.m["target"]) + len(a.m["host"])
	if a.cmd == "compare" && targets < 2 {
		return 2, bad("Name at least two hosts to compare, for example --host qa=https://qa.example.com --host live=https://example.com")
	}
	if a.has("name") {
		b["name"] = a.get("name")
	}
	if a.cmd == "compare" || a.has("baseline") {
		b["compare"] = "baseline"
	}
	if n := a.get("baseline"); n != "" { // the order on the command line is kept: saved targets first, then hosts
		i := slices.IndexFunc(a.m["target"], func(x string) bool { return strings.EqualFold(x, n) })
		if i >= 0 {
			b["baselineId"] = b["targetIds"].([]string)[i]
		} else if i = slices.IndexFunc(a.m["host"], func(x string) bool { return x == n || strings.HasPrefix(x, n+"=") }); i >= 0 {
			b["baselineId"] = fmt.Sprintf("host-%d", i+1)
		} else {
			return 2, bad("--baseline must be one of the targets or hosts")
		}
	}
	if a.has("ignore") {
		b["rules"] = map[string]any{"ignore": a.m["ignore"]}
	}
	if a.has("noise") {
		b["noise"] = a.get("noise")
	}
	b["stopOnFail"] = a.has("stop-on-fail")
	if a.has("delay") {
		sec, err := seconds("delay", a.get("delay"))
		if err != nil {
			return 2, err
		}
		b["delayMs"] = int(sec * 1000)
	}
	if a.has("data-file") {
		rows, err := readRows(a.get("data-file"))
		if err != nil {
			return 2, err
		}
		b["rows"] = rows
	}
	if a.has("suite") { // the saved test keeps its own settings
		for _, k := range []string{"stopOnFail", "name", "noise", "delayMs"} {
			delete(b, k)
		}
	}
	var started struct{ ID, Name string }
	if err := a.start("/api/tests/run", b, &started); err != nil {
		return 2, err
	}
	path, shown, r := "/api/tests/"+started.ID, 0, &suite.Result{}
	quiet := a.has("quiet")
	err := a.wait(200*time.Millisecond, []string{path + "/stop"}, func() (bool, error) {
		r = &suite.Result{}
		if err := a.call("GET", path, nil, r); err != nil {
			return false, err
		}
		for ; shown < len(r.Steps); shown++ {
			if !quiet {
				a.step(r, r.Steps[shown])
			}
		}
		return r.Status != "running", nil
	})
	if err != nil {
		return 2, err
	}
	fmt.Fprintln(a.out)
	for _, t := range r.Targets {
		fmt.Fprintf(a.out, "%s: %d passed, %d failed", t.Name, t.Passed, t.Failed)
		if t.Skipped > 0 {
			fmt.Fprintf(a.out, ", %d skipped", t.Skipped)
		}
		fmt.Fprintln(a.out)
	}
	if err := a.export(path, "", "html", "junit", "json"); err != nil {
		return 2, err
	}
	if r.Status != "passed" {
		fmt.Fprintf(a.out, "✖ %s %s\n", r.Name, strings.ToUpper(r.Status))
		return 1, nil
	}
	fmt.Fprintf(a.out, "✔ %s PASSED\n", r.Name)
	return 0, nil
}

func (a *app) step(r *suite.Result, s *suite.Step) {
	mark := "✔"
	var cells []string
	for i, c := range s.Cells {
		if c.Verdict == suite.Fail {
			mark = "✖"
		}
		text := c.Verdict
		if c.Status > 0 {
			text = fmt.Sprintf("%d %s", c.Status, ms(&c.TimeMs))
		}
		if len(s.Cells) > 1 {
			text = r.Targets[i].Name + " " + text
		}
		cells = append(cells, text)
	}
	fmt.Fprintf(a.out, "%s %s  [%s]\n", mark, s.Label(), strings.Join(cells, " | "))
	for i, c := range s.Cells {
		for n, why := range c.Reasons() {
			if n == 10 {
				fmt.Fprintf(a.out, "    ... and %d more\n", len(c.Reasons())-n)
				break
			}
			fmt.Fprintf(a.out, "    %s: %s\n", r.Targets[i].Name, why)
		}
	}
}

/* ---------------------------------------------------------------- run */

func (a *app) load() (int, error) {
	b, cfg := map[string]any{}, model.DefaultRun()
	if a.has("preset") {
		if len(a.pos) > 0 || a.has("collection") {
			return 2, bad("Use either --preset or a file or collection")
		}
		w, err := a.workspace()
		if err != nil {
			return 2, err
		}
		p, err := find("The saved load test", a.get("preset"), w.Presets, func(p *server.Preset) string { return p.ID }, func(p *server.Preset) string { return p.Name })
		if err != nil {
			return 2, err
		}
		if cfg = p.Config; cfg.Name == "" {
			cfg.Name = p.Name
		}
		b["target"], b["environmentId"], b["targetIds"] = p.Target, p.EnvironmentID, p.TargetIDs
	} else {
		req, col, ids, saved, err := a.source()
		if err != nil {
			return 2, err
		}
		if req != nil {
			b["target"], cfg.Name = server.RunTarget{Type: "request", Request: req}, req.Name
		} else {
			if b["target"], cfg.Name = (server.RunTarget{Type: "collection", CollectionID: col.ID, RequestIDs: ids}), col.Name; !saved {
				b["collection"] = col
			}
		}
	}
	cfg, err := a.config(cfg)
	if err != nil {
		return 2, err
	}
	b["config"] = cfg
	if err := a.surroundings(b); err != nil {
		return 2, err
	}
	var started struct{ Runs []struct{ ID, Name string } }
	if err := a.start("/api/runs", b, &started); err != nil {
		return 2, err
	}
	quiet, code := a.has("quiet"), 0
	var stops []string
	for _, x := range started.Runs {
		stops = append(stops, "/api/runs/"+x.ID+"/stop")
	}
	results := make([]*load.Result, len(started.Runs))
	last := time.Now()
	err = a.wait(500*time.Millisecond, stops, func() (bool, error) {
		all, show := true, !quiet && time.Since(last) >= 5*time.Second
		if show {
			last = time.Now()
		}
		for i, x := range started.Runs {
			if results[i] != nil {
				continue
			}
			var raw []byte
			if err := a.call("GET", "/api/runs/"+x.ID, nil, &raw); err != nil {
				return false, err
			}
			r := &load.Result{}
			if err := json.Unmarshal(raw, r); err != nil {
				return false, err
			}
			if r.Thresholds != nil { // only a stored result has them
				results[i] = r
				continue
			}
			if all = false; show {
				s := r.Summary
				fmt.Fprintf(a.err, "%s  %.0fs  %.0f/s  %d requests  %.2f%% failed  p95 %s\n", r.Name, r.ElapsedSec, r.Live.CurrentRPS, s.Count, s.ErrorRate, ms(s.Latency.P95))
			}
		}
		return all, nil
	})
	if err != nil {
		return 2, err
	}
	for _, r := range results {
		good := r.Passed && r.Status == "completed"
		if !good {
			code = 1
		}
		if quiet {
			fmt.Fprintln(a.out, ojson.Compact(ojson.From(map[string]any{"name": r.Name, "status": r.Status, "passed": good, "count": r.Summary.Count, "rps": r.Summary.RPS, "errorRate": r.Summary.ErrorRate, "latency": r.Summary.Latency, "thresholds": r.Thresholds})))
		} else {
			a.summary(r, good)
		}
		suffix := ""
		if len(results) > 1 {
			suffix = unsafeName.ReplaceAllString(r.TargetName, "_")
		}
		if err := a.export("/api/runs/"+r.ID, suffix, "html", "junit", "json", "csv"); err != nil {
			return 2, err
		}
	}
	return code, nil
}

var unsafeName = regexp.MustCompile(`[^\w.-]+`)

func ms(v *float64) string {
	switch {
	case v == nil:
		return "-"
	case *v < 10:
		return fmt.Sprintf("%.2f ms", *v)
	case *v < 1000:
		return fmt.Sprintf("%.0f ms", *v)
	}
	return fmt.Sprintf("%.2f s", *v/1000)
}

func (a *app) summary(r *load.Result, good bool) {
	p := func(format string, x ...any) { fmt.Fprintf(a.out, format+"\n", x...) }
	s, l := r.Summary, r.Summary.Latency
	p("\n%s", r.Name)
	p("  requests ... %d in %.1f s (%.1f/s)", s.Count, r.ElapsedSec, s.RPS)
	p("  failed ..... %d (%.2f%%), %d without an answer", s.Failed, s.ErrorRate, s.NetErrors)
	p("  latency .... avg %s, p50 %s, p90 %s, p95 %s, p99 %s, max %s", ms(l.Avg), ms(l.P50), ms(l.P90), ms(l.P95), ms(l.P99), ms(l.Max))
	if n := r.Live.Dropped; n > 0 {
		p("  dropped .... %d (too many requests in progress)", n)
	}
	if c := r.Callbacks; c.Tracked > 0 {
		p("  callbacks .. %d of %d arrived, %d missing, p95 %s", c.Received, c.Tracked, c.Timeouts, ms(c.Latency.P95))
	}
	if len(r.PerRequest) > 1 {
		for _, m := range r.PerRequest {
			p("  %-40.40s %8d  %6.2f%% failed  p95 %s", m.Name, m.Count, m.ErrorRate, ms(m.Latency.P95))
		}
	}
	errs := slices.SortedFunc(maps.Keys(s.Errors), func(x, y string) int { return cmp.Or(cmp.Compare(s.Errors[y], s.Errors[x]), cmp.Compare(x, y)) })
	for _, e := range errs[:min(5, len(errs))] {
		p("  %8d x %s", s.Errors[e], e)
	}
	for _, t := range r.Thresholds {
		mark := "✔"
		if !t.Pass {
			mark = "✖"
		}
		p("  %s %s", mark, t.Text())
	}
	if good {
		p("✔ PASSED")
	} else if r.Status != "completed" {
		p("✖ %s %s", strings.ToUpper(r.Status), r.Reason)
	} else {
		p("✖ FAILED")
	}
}

/* ------------------------------------------------------------ convert */

func (a *app) convert() (int, error) {
	if len(a.pos) != 1 {
		return 2, bad("Name one file to convert")
	}
	in, err := readInput(a.pos[0])
	if err != nil {
		return 2, err
	}
	col := in.Collection
	switch in.Kind {
	case "request":
		col = (&model.Collection{Name: in.Request.Name, Requests: []*model.Request{in.Request}}).Normalize()
	case "workspace":
		if !a.has("collection") {
			return 2, bad("This is a workspace: choose a collection with --collection NAME")
		}
		if col, err = find("The collection", a.get("collection"), in.Workspace.Collections, colID, colName); err != nil {
			return 2, err
		}
	case "environment":
		return 2, bad("Environments cannot be converted")
	}
	native := ojson.Of("format", "apistorm-collection", "version", 1, "collection", col)
	out := ""
	switch to := strings.ToLower(a.get("to")); to {
	case "openapi":
		out = ojson.Pretty(convert.ToOpenAPI(col))
	case "openapi-yaml", "yaml":
		out, err = convert.ToYAML(convert.ToOpenAPI(col))
	case "postman":
		out = ojson.Pretty(convert.ToPostman(col))
	case "apistorm":
		out = ojson.Pretty(native)
	case "apistorm-yaml":
		out, err = convert.ToYAML(native)
	case "k6":
		cfg := model.DefaultRun()
		if cfg, err = a.config(cfg); err == nil {
			out = convert.ToK6(convert.K6{Name: col.Name, Requests: col.Requests, Collection: col, Config: cfg, CallbackBase: a.get("cb-base")})
		}
	case "curl":
		for _, r := range col.Requests {
			if !r.IsHTTP() {
				continue
			}
			out += "# " + strings.ReplaceAll(r.Name, "\n", " ") + "\n"
			if p, err := engine.Prepare(r, &tmpl.Ctx{Raw: true}, col, nil); err != nil {
				out += "# skipped: " + strings.ReplaceAll(err.Error(), "\n", " ") + "\n\n"
			} else {
				out += convert.ToCurl(p, false, r.Settings.Insecure) + "\n\n"
			}
		}
	default:
		return 2, bad("--to must be openapi, openapi-yaml, postman, apistorm, apistorm-yaml, curl or k6")
	}
	if err != nil {
		return 2, err
	}
	out = strings.TrimRight(out, "\n") + "\n"
	if !a.has("out") {
		_, err = io.WriteString(a.out, out)
		return 0, err
	}
	if err := os.WriteFile(a.get("out"), []byte(out), 0o644); err != nil {
		return 2, err
	}
	fmt.Fprintf(a.err, "%d request(s) written to %s\n", len(col.Requests), a.get("out"))
	return 0, nil
}
