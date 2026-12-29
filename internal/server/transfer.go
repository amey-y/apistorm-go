package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"apistorm/internal/convert"
	"apistorm/internal/engine"
	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/store"
	"apistorm/internal/suite"
	"apistorm/internal/tmpl"
)

/* ----------------------------------------------------------------- import */

type summary struct {
	Collections  []string `json:"collections"`
	Environments []string `json:"environments"`
	Requests     int      `json:"requests"`
	Source       string   `json:"source"`
	CollectionID string   `json:"collectionId,omitempty"`
}

func (s *Server) importText(c *call) (any, error) {
	var b struct{ Text, Filename, URL, Mode, SaveTo string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if b.URL != "" {
		var err error
		if b.Text, b.Filename, err = convert.Fetch(b.URL); err != nil {
			return nil, err
		}
	}
	in, err := convert.Detect(b.Text, b.Filename)
	if err != nil {
		return nil, err
	}
	if in.Errors == nil {
		in.Errors = []string{}
	}
	if in.Kind == "request" {
		if b.SaveTo != "" {
			if _, err := s.st.Get("collection", b.SaveTo); err != nil {
				return nil, err
			}
			in.Request.ID = model.UUID()
			d, err := s.st.Put(requestPut(b.SaveTo, in.Request, c.user.Name, 0))
			if err != nil {
				return nil, err
			}
			in.Request.Rev = d.Rev
			s.changed(c)
		}
		return ok{"kind": "request", "request": in.Request, "saved": b.SaveTo != "", "errors": in.Errors}, nil
	}
	sum, err := s.apply(c, in, b.Mode == "replace")
	if err != nil {
		return nil, err
	}
	s.changed(c)
	if in.Kind == "workspace" {
		if err := s.loadReceivers(); err != nil {
			return nil, err
		}
		if err := s.smpp.load(); err != nil {
			return nil, err
		}
		if err := s.sched.load(false); err != nil {
			return nil, err
		}
		for _, k := range []string{"presets", "bins", "mocks", "listeners", "schedules", "suites", "targets", "smpp"} {
			s.hub.emit("", k+"-changed", ok{})
		}
	}
	return ok{"kind": in.Kind, "summary": sum, "errors": in.Errors}, nil
}

func (s *Server) apply(c *call, in *convert.Imported, replace bool) (*summary, error) {
	by := c.user.Name
	sum := &summary{Collections: []string{}, Environments: []string{}, Source: in.Source}
	var puts []store.Put
	// imported documents get new ids; other documents that point to them are changed accordingly
	var renamed []string
	fresh := func(id *string) {
		if replace && goodID.MatchString(*id) {
			return // a restored backup keeps its ids
		}
		old := *id
		if *id = model.UUID(); len(old) >= 8 {
			renamed = append(renamed, old, *id)
		}
	}
	col := func(x *model.Collection) {
		x.Rev = 0
		fresh(&x.ID)
		for _, r := range x.Normalize().Requests {
			r.Rev = 0
			fresh(&r.ID)
		}
		puts = append(puts, collectionPuts(x, by)...)
		sum.Collections, sum.CollectionID = append(sum.Collections, x.Name), x.ID
		sum.Requests += len(x.Requests)
	}
	env := func(x *model.Environment) {
		if fresh(&x.ID); x.Name == "" {
			x.Name = "Imported environment"
		}
		puts = append(puts, environmentPut(x, by, 0))
		sum.Environments = append(sum.Environments, x.Name)
	}
	switch in.Kind {
	case "collection":
		col(in.Collection)
	case "environment":
		env(in.Environment)
	case "workspace":
		if replace && !c.user.Can(store.Admin) {
			return nil, model.Errf(403, "Only administrators can replace everything")
		}
		w := in.Workspace
		g, err := s.globals()
		if err != nil {
			return nil, err
		}
		have := map[string]bool{}
		if replace {
			g.Variables = []model.KV{}
			for _, k := range [][2]string{{"collection", "request"}, {"environment", ""}, {"preset", ""}, {"target", ""}, {"suite", ""}, {"golden", ""}, {"spec", ""}, {"schedule", ""}, {"smstemplate", ""}, {"genpreset", ""}} { // all stay in the change history
				docs, err := s.st.List(k[0], "")
				if err != nil {
					return nil, err
				}
				for _, d := range docs {
					if err := s.st.Delete(k[0], d.ID, nameOf(d.Body), by, k[1]); err != nil {
						return nil, err
					}
				}
			}
		}
		for _, v := range g.Variables {
			have[v.Key] = true
		}
		for _, v := range w.Globals {
			if !have[v.Key] {
				g.Variables = append(g.Variables, v)
			}
		}
		for _, x := range w.Collections {
			col(x)
		}
		for _, x := range w.Environments {
			env(x)
		}
		puts = append(puts, globalsPut(g.Variables, by, 0))
		more, err := rawPuts(w, by, !replace, strings.NewReplacer(renamed...))
		if err != nil {
			return nil, err
		}
		puts = append(puts, more...)
	}
	_, err := s.st.PutAll(puts)
	return sum, err
}

func nameOf(body []byte) string {
	var v struct{ Name string }
	_ = json.Unmarshal(body, &v)
	return v.Name
}

// rawPuts takes over documents that only other parts of the program look into. When they come from
// another computer they get new ids, and everything that opens ports or runs by itself starts switched off.
func rawPuts(w *convert.Workspace, by string, foreign bool, rename *strings.Replacer) ([]store.Put, error) {
	var out []store.Put
	var renamed []string
	if foreign { // suites point to targets
		for _, raw := range slices.Concat(w.Targets, w.SMPP, w.Centres) { // tests and mocks point to these
			var t struct{ ID string }
			if json.Unmarshal(raw, &t) == nil && len(t.ID) >= 8 {
				renamed = append(renamed, t.ID, model.UUID())
			}
		}
	}
	targets := strings.NewReplacer(renamed...)
	for _, x := range w.Specs {
		if id := rename.Replace(x.CollectionID); goodID.MatchString(id) {
			out = append(out, store.Put{Kind: "spec", ID: id, Name: "API description", By: by, Body: x.Spec})
		}
	}
	for _, raw := range w.Golden {
		raw = []byte(rename.Replace(string(raw)))
		var g golden
		if err := json.Unmarshal(raw, &g); err != nil {
			return nil, model.Errf(400, "The file is damaged: a saved reply cannot be read")
		}
		out = append(out, store.Put{Kind: "golden", ID: suite.GoldenKey(g.RequestID, g.Row), Name: g.Name, By: by, Body: raw})
	}
	for _, k := range []struct {
		kind string
		list []json.RawMessage
	}{{"preset", w.Presets}, {"bin", w.Bins}, {"listener", w.Listeners}, {"mock", w.Mocks}, {"schedule", w.Schedules}, {"target", w.Targets}, {"suite", w.Suites}, {"smpp", w.SMPP}, {"smsc", w.Centres}, {"smstemplate", w.Messages}, {"genpreset", w.Generators}} {
		for _, raw := range k.list {
			v, err := ojson.Parse([]byte(targets.Replace(rename.Replace(string(raw)))))
			o, isObject := v.(*ojson.Object)
			if err != nil || !isObject {
				return nil, model.Errf(400, "The file is damaged: a %s cannot be read", k.kind)
			}
			id := ojson.String(o.V("id"))
			if !slices.Contains([]string{"bin", "target", "smpp", "smsc"}, k.kind) && foreign || !goodID.MatchString(id) { // the id of a bin is its address
				id = model.UUID()
				o.Set("id", id)
			}
			if by != "import" && (k.kind == "listener" || k.kind == "mock" || k.kind == "schedule") {
				o.Set("enabled", false)
			}
			if by != "import" && k.kind == "smsc" {
				o.Set("enabled", false)
			}
			if by != "import" && k.kind == "smpp" {
				o.Set("autoConnect", false)
			}
			out = append(out, store.Put{Kind: k.kind, ID: id, Name: ojson.String(o.V("name")), By: by, Body: []byte(ojson.Compact(o))})
		}
	}
	return out, nil
}

/* ----------------------------------------------------------------- export */

func (s *Server) exportCollection(c *call) (any, error) {
	t := &target{CollectionID: c.id(), EnvironmentID: c.query("environmentId")}
	if err := s.surroundings(t); err != nil {
		return nil, err
	}
	if t.col == nil {
		return nil, model.Errf(404, "Collection not found")
	}
	if !c.user.Can(store.Editor) {
		maskCollection(t.col)
		maskVars(t.glob.Variables)
		if t.env != nil {
			maskVars(t.env.Variables)
		}
	}
	col := t.col
	bare(col)
	native := ojson.Of("format", "apistorm-collection", "version", 1, "exportedAt", time.Now().UTC().Format(time.RFC3339), "collection", col)
	yml := func(ext string, v any) (any, error) {
		text, err := convert.ToYAML(v)
		if err == nil {
			c.download(col.Name+ext, "application/yaml", text)
		}
		return nil, err
	}
	switch f := c.query("format"); f {
	case "", "native":
		c.download(col.Name+".apistorm.json", "application/json", ojson.Pretty(native))
	case "yaml":
		return yml(".apistorm.yaml", native)
	case "postman":
		c.download(col.Name+".postman_collection.json", "application/json", ojson.Pretty(convert.ToPostman(col)))
	case "openapi":
		c.download(col.Name+".openapi.json", "application/json", ojson.Pretty(convert.ToOpenAPI(col)))
	case "openapi-yaml":
		return yml(".openapi.yaml", convert.ToOpenAPI(col))
	case "k6":
		c.download(col.Name+".k6.js", "text/javascript", convert.ToK6(s.k6(t, col.Name, col.Requests)))
	case "curl":
		var parts []string
		for _, r := range col.Requests {
			if !r.IsHTTP() {
				continue
			}
			ctx := &tmpl.Ctx{Raw: true}
			if c.query("resolve") == "1" {
				ctx = s.ctx(t)
			}
			text := "# " + strings.ReplaceAll(r.Name, "\n", " ") + "\n"
			if p, err := engine.Prepare(r, ctx, col, nil); err != nil {
				text += "# skipped: " + strings.ReplaceAll(err.Error(), "\n", " ")
			} else {
				text += convert.ToCurl(p, false, r.Settings.Insecure)
			}
			parts = append(parts, text)
		}
		c.download(col.Name+".curl.sh", "text/plain", strings.Join(parts, "\n\n")+"\n")
	default:
		return nil, model.Errf(400, "Unknown format %s", f)
	}
	return nil, nil
}

// bare removes the revision numbers, which mean nothing elsewhere.
func bare(c *model.Collection) {
	c.Rev = 0
	for _, r := range c.Requests {
		r.Rev = 0
	}
}

func (s *Server) exportEnvironment(c *call) (any, error) {
	e, err := s.environment(c.id())
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, model.Errf(404, "Environment not found")
	}
	if e.Rev = 0; !c.user.Can(store.Editor) {
		maskVars(e.Variables)
	}
	if c.query("format") == "postman" {
		c.download(e.Name+".postman_environment.json", "application/json", ojson.Pretty(convert.EnvironmentToPostman(e)))
	} else {
		c.download(e.Name+".apistorm-env.json", "application/json", ojson.Pretty(ojson.Of("format", "apistorm-environment", "version", 1, "environment", e)))
	}
	return nil, nil
}

func (s *Server) exportWorkspace(c *call) (any, error) {
	w := &convert.Workspace{Format: "apistorm-workspace", Version: 1, ExportedAt: time.Now().UTC().Format(time.RFC3339)}
	var err error
	if w.Collections, err = s.collections(); err != nil {
		return nil, err
	}
	for _, x := range w.Collections {
		bare(x)
	}
	if w.Environments, err = s.environments(); err != nil {
		return nil, err
	}
	for _, x := range w.Environments {
		x.Rev = 0
	}
	g, err := s.globals()
	if err != nil {
		return nil, err
	}
	w.Globals = g.Variables
	for kind, to := range map[string]*[]json.RawMessage{"preset": &w.Presets, "bin": &w.Bins, "listener": &w.Listeners, "mock": &w.Mocks, "schedule": &w.Schedules, "target": &w.Targets, "suite": &w.Suites, "golden": &w.Golden, "smpp": &w.SMPP, "smsc": &w.Centres, "smstemplate": &w.Messages, "genpreset": &w.Generators} {
		if *to, err = s.raw(kind); err != nil {
			return nil, err
		}
	}
	specs, err := s.st.List("spec", "")
	if err != nil {
		return nil, err
	}
	for _, d := range specs {
		w.Specs = append(w.Specs, convert.APISpec{CollectionID: d.ID, Spec: d.Body})
	}
	c.download("apistorm-workspace-"+time.Now().Format("2006-01-02")+".json", "application/json", ojson.Pretty(w))
	return nil, nil
}

/* ------------------------------------------------------------ first start */

// firstStart takes over the data of the Node version when it lies in the same folder, or adds examples.
func (s *Server) firstStart() error {
	if _, err := s.st.Get("meta", "started"); err == nil {
		return nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if s.cfg.Headless { // the next real start does it
		return nil
	}
	owner := local
	if users, err := s.st.Users(); err != nil {
		return err
	} else if len(users) > 0 {
		owner = users[0]
	}
	if _, err := os.Stat(filepath.Join(s.cfg.DataDir, "collections.json")); err == nil {
		msg, err := Migrate(s.st, s.cfg.DataDir, owner)
		if err != nil {
			return fmt.Errorf("taking over the data of the previous version failed: %w", err)
		}
		s.cfg.Log(msg)
	} else if err := s.examples(owner); err != nil {
		return err
	}
	_, err := s.st.Put(store.Put{Kind: "meta", ID: "started", Body: []byte("{}"), Quiet: true})
	return err
}

func (s *Server) examples(owner *store.User) error {
	env := &model.Environment{ID: model.UUID(), Name: "Local", Variables: []model.KV{model.Pair("baseUrl", "http://localhost:8080")}}
	status := func(v string) []model.Assertion {
		return []model.Assertion{{Type: "status", Op: "eq", Value: model.Text(v), Enabled: model.Bool(true)}}
	}
	col := (&model.Collection{Name: "Getting started", Description: "Sample requests to the public demo service httpbin.org. Its address is the variable exampleApi of this collection.",
		Variables: []model.KV{model.Pair("exampleApi", "https://httpbin.org")}, Requests: []*model.Request{
			{Name: "Get JSON", URL: "{{exampleApi}}/json", Assertions: status("200")},
			{Name: "Create user (POST JSON)", Method: "POST", URL: "{{exampleApi}}/post", Headers: []model.KV{model.Pair("X-Trace-Id", "{{$uuid}}")},
				Body:       model.Body{Mode: "json", Raw: "{\n  \"name\": \"{{$randomFullName}}\",\n  \"email\": \"{{$randomEmail}}\",\n  \"age\": {{$randomInt(18,70)}}\n}"},
				Assertions: append(status("2xx"), model.Assertion{Type: "jsonPath", Path: "$.json.name", Op: "exists", Enabled: model.Bool(true)}),
				Extract:    []model.Extract{{Var: "lastUserName", From: "json", Path: "$.json.name", Enabled: model.Bool(true)}}},
		}}).FreshIDs()
	puts := append(collectionPuts(col, "ApiStorm"), environmentPut(env, "ApiStorm", 0),
		store.Put{Kind: "prefs", ID: owner.ID, Body: body(ok{"activeEnvironmentId": env.ID}), Quiet: true})
	_, err := s.st.PutAll(puts)
	return err
}

// Migrate copies the data of the Node version. Its files are only read.
func Migrate(st *store.Store, dir string, owner *store.User) (string, error) {
	const by = "import"
	load := func(name string, v any) error {
		b, err := os.ReadFile(filepath.Join(dir, name+".json"))
		if os.IsNotExist(err) {
			return nil
		}
		if err == nil {
			err = json.Unmarshal(b, v)
		}
		if err != nil {
			return fmt.Errorf("%s.json: %w", name, err)
		}
		return nil
	}
	w := &convert.Workspace{}
	var set struct {
		Settings
		ActiveEnvironmentID *string `json:"activeEnvironmentId"`
	}
	set.Settings = Settings{LoadHosts: []string{}, HistoryLimit: 300, CallbackWaitMs: 60000, ScriptTimeoutMs: 5000, MaxConcurrentRuns: 10, HistoryDays: 30, RunDays: 90, CallbackDays: 14, RevisionDays: 90}
	var history, runs []json.RawMessage
	for name, v := range map[string]any{"collections": &w.Collections, "environments": &w.Environments, "globals": &w.Globals, "presets": &w.Presets, "bins": &w.Bins, "listeners": &w.Listeners,
		"mocks": &w.Mocks, "schedules": &w.Schedules, "settings": &set, "history": &history, "runs-index": &runs} {
		if err := load(name, v); err != nil {
			return "", err
		}
	}
	var puts []store.Put
	n, seen := 0, map[string]bool{}
	unique := func(id *string) { // hand-edited files may contain an id twice
		if !goodID.MatchString(*id) || seen[*id] {
			*id = model.UUID()
		}
		seen[*id] = true
	}
	for _, c := range w.Collections {
		c.Normalize()
		unique(&c.ID)
		for _, r := range c.Requests {
			unique(&r.ID)
		}
		puts, n = append(puts, collectionPuts(c, by)...), n+len(c.Requests)
	}
	for _, e := range w.Environments {
		unique(&e.ID)
		puts = append(puts, environmentPut(e, by, 0))
	}
	if w.Globals != nil {
		puts = append(puts, globalsPut(w.Globals, by, 0))
	}
	more, err := rawPuts(w, by, false, strings.NewReplacer())
	if err != nil {
		return "", err
	}
	puts = append(puts, more...)
	puts = append(puts, store.Put{Kind: "settings", ID: "settings", Name: "Settings", By: by, Body: body(set.Settings)})
	if set.ActiveEnvironmentID != nil {
		puts = append(puts, store.Put{Kind: "prefs", ID: owner.ID, Body: body(ok{"activeEnvironmentId": *set.ActiveEnvironmentID}), Quiet: true})
	}
	if _, err := st.PutAll(puts); err != nil {
		return "", err
	}
	type stamp struct {
		ID, At    string
		StartedAt string
	}
	when := func(s string) int64 {
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			return time.Now().UnixMilli()
		}
		return t.UnixMilli()
	}
	for i := len(history) - 1; i >= 0; i-- { // oldest first
		var x stamp
		if json.Unmarshal(history[i], &x) != nil || x.ID == "" {
			continue
		}
		if err := st.AddEntry(store.Entry{Kind: "history", ID: x.ID, Owner: owner.ID, At: when(x.At), Body: history[i]}); err != nil {
			return "", err
		}
	}
	lost := 0
	for i := len(runs) - 1; i >= 0; i-- {
		var x stamp
		if json.Unmarshal(runs[i], &x) != nil || !goodID.MatchString(x.ID) {
			continue
		}
		detail, err := os.ReadFile(filepath.Join(dir, "runs", x.ID+".json"))
		if err != nil || !json.Valid(detail) {
			lost++
			continue
		}
		if err := st.AddEntry(store.Entry{Kind: "run", ID: x.ID, Owner: owner.ID, At: when(x.StartedAt), Body: runs[i], Detail: detail}); err != nil {
			return "", err
		}
	}
	msg := fmt.Sprintf("Took over from the previous version: %d collections with %d requests, %d environments, %d history items, %d load test results. The old files in %s were not changed.",
		len(w.Collections), n, len(w.Environments), len(history), len(runs)-lost, dir)
	if lost > 0 {
		msg += fmt.Sprintf(" %d load test results could not be read.", lost)
	}
	return msg, nil
}

/* ------------------------------------------------------ automatic cleanup */

func (s *Server) cleanupLoop(ctx context.Context) {
	t := time.NewTimer(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.expire(time.Now()); err != nil {
				s.cfg.Log("cleanup: " + err.Error())
			}
			t.Reset(time.Hour)
		}
	}
}

// expire deletes what is older than the settings allow.
func (s *Server) expire(now time.Time) error {
	set, err := s.settings()
	if err != nil {
		return err
	}
	var total int64
	for _, x := range []struct {
		kind string
		days int
	}{{"history", set.HistoryDays}, {"run", set.RunDays}, {"test", set.RunDays}, {"callback", set.CallbackDays}, {"revisions", set.RevisionDays}} {
		if x.days == 0 {
			continue
		}
		before := now.AddDate(0, 0, -x.days).UnixMilli()
		var n int64
		if x.kind == "revisions" {
			n, err = s.st.DeleteRevisions(before)
		} else {
			n, err = s.st.DeleteEntries(store.Prune{Kind: x.kind, Before: before})
		}
		if err != nil {
			return err
		}
		total += n
	}
	if total > 0 {
		s.rcv.rec.recount()
		return s.st.Compact()
	}
	return nil
}
