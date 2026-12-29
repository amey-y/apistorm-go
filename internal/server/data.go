package server

import (
	"encoding/json"
	"errors"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"apistorm/internal/model"
	"apistorm/internal/ojson"
	"apistorm/internal/store"
)

// Settings apply to the whole server, except the active environment, which everybody chooses for themselves.
type Settings struct {
	PublicCallbackBase string   `json:"publicCallbackBase"`
	HistoryLimit       int      `json:"historyLimit"` // per user
	CallbackWaitMs     int      `json:"callbackWaitMs"`
	ScriptTimeoutMs    int      `json:"scriptTimeoutMs"`
	MaxConcurrentRuns  int      `json:"maxConcurrentRuns"`
	LoadHosts          []string `json:"loadHosts"` // only these may get load, for example *.test.example.com; empty allows all
	// days until something is deleted automatically; 0 keeps it
	HistoryDays         int    `json:"historyDays"`
	RunDays             int    `json:"runDays"`
	CallbackDays        int    `json:"callbackDays"`
	RevisionDays        int    `json:"revisionDays"`
	FileDays            int    `json:"fileDays"` // generated files
	ActiveEnvironmentID string `json:"activeEnvironmentId"`
}

func (s *Server) settings() (Settings, error) {
	v := Settings{LoadHosts: []string{}, HistoryLimit: 300, CallbackWaitMs: 60000, ScriptTimeoutMs: 5000, MaxConcurrentRuns: 10, HistoryDays: 30, RunDays: 90, CallbackDays: 14, RevisionDays: 90, FileDays: 30}
	d, err := s.st.Get("settings", "settings")
	if errors.Is(err, store.ErrNotFound) {
		return v, nil
	}
	if err == nil {
		err = json.Unmarshal(d.Body, &v)
	}
	return v, err
}

func (s *Server) settingsFor(u *store.User) (Settings, error) {
	v, err := s.settings()
	if err != nil {
		return v, err
	}
	v.ActiveEnvironmentID = ""
	if d, err := s.st.Get("prefs", u.ID); err == nil {
		var p struct{ ActiveEnvironmentID string }
		_ = json.Unmarshal(d.Body, &p)
		v.ActiveEnvironmentID = p.ActiveEnvironmentID
	}
	return v, nil
}

func (s *Server) putSettings(c *call) (any, error) {
	var patch map[string]json.RawMessage
	if err := c.read(&patch); err != nil {
		return nil, err
	}
	if v, has := patch["activeEnvironmentId"]; has {
		var id string
		if json.Unmarshal(v, &id) != nil {
			return nil, model.Errf(400, "activeEnvironmentId must be a text")
		}
		if _, err := s.st.Put(store.Put{Kind: "prefs", ID: c.user.ID, By: c.user.Name, Body: []byte(ojson.Compact(ojson.Of("activeEnvironmentId", id))), Quiet: true}); err != nil {
			return nil, err
		}
		delete(patch, "activeEnvironmentId")
	}
	if len(patch) > 0 {
		if !c.user.Can(store.Admin) {
			return nil, model.Errf(403, "Only administrators can change the settings of the server")
		}
		v, err := s.settings()
		if err != nil {
			return nil, err
		}
		raw, _ := json.Marshal(patch)
		if err := json.Unmarshal(raw, &v); err != nil {
			return nil, model.Errf(400, "Invalid setting: %v", err)
		}
		v.ActiveEnvironmentID = ""
		v.HistoryLimit = min(max(v.HistoryLimit, 10), 10000)
		v.CallbackWaitMs = min(max(v.CallbackWaitMs, 1000), 3_600_000)
		v.ScriptTimeoutMs = min(max(v.ScriptTimeoutMs, 100), 300_000)
		v.MaxConcurrentRuns = min(max(v.MaxConcurrentRuns, 1), 100)
		for _, d := range []*int{&v.HistoryDays, &v.RunDays, &v.CallbackDays, &v.RevisionDays, &v.FileDays} {
			*d = min(max(*d, 0), 3650)
		}
		hosts := []string{}
		for _, h := range v.LoadHosts {
			if h = strings.TrimSpace(h); h == "" {
				continue
			}
			if _, err := path.Match(h, "x"); err != nil || strings.ContainsAny(h, "/ ") {
				return nil, model.Errf(400, "%q is not a host name. Write it without http:// and use * for any text", h)
			}
			hosts = append(hosts, h)
		}
		v.LoadHosts = hosts
		if err := httpAddress("The public callback base URL", v.PublicCallbackBase); err != nil {
			return nil, err
		}
		body, _ := json.Marshal(v)
		if _, err := s.st.Put(store.Put{Kind: "settings", ID: "settings", Name: "Settings", By: c.user.Name, Body: body}); err != nil {
			return nil, err
		}
		s.hub.emit("", "settings-changed", ok{})
		s.selfHosts()
		s.files.SetRetention(days(v.FileDays))
	}
	return s.settingsFor(c.user)
}

/* ---------------------------------------------------------------- reading */

func collectionOf(d *store.Doc) (*model.Collection, error) {
	v := &model.Collection{}
	if err := json.Unmarshal(d.Body, v); err != nil {
		return nil, err
	}
	v.ID, v.Rev, v.Requests = d.ID, d.Rev, nil
	return v.Normalize(), nil
}

func requestOf(d *store.Doc) (*model.Request, error) {
	v := &model.Request{}
	if err := json.Unmarshal(d.Body, v); err != nil {
		return nil, err
	}
	v.ID, v.Rev = d.ID, d.Rev
	return v.Normalize(), nil
}

func environmentOf(d *store.Doc) (*model.Environment, error) {
	v := &model.Environment{}
	if err := json.Unmarshal(d.Body, v); err != nil {
		return nil, err
	}
	if v.ID, v.Rev = d.ID, d.Rev; v.Variables == nil {
		v.Variables = []model.KV{}
	}
	return v, nil
}

func (s *Server) collections() ([]*model.Collection, error) {
	docs, err := s.st.List("collection", "")
	if err != nil {
		return nil, err
	}
	reqs, err := s.st.List("request", "*")
	if err != nil {
		return nil, err
	}
	out, byID := []*model.Collection{}, map[string]*model.Collection{}
	for _, d := range docs {
		c, err := collectionOf(d)
		if err != nil {
			return nil, err
		}
		out, byID[c.ID] = append(out, c), c
	}
	for _, d := range reqs {
		if c := byID[d.Parent]; c != nil {
			r, err := requestOf(d)
			if err != nil {
				return nil, err
			}
			c.Requests = append(c.Requests, r)
		}
	}
	return out, nil
}

// collection returns nil without an error when id is empty or unknown.
func (s *Server) collection(id string) (*model.Collection, error) {
	if id == "" {
		return nil, nil
	}
	d, err := s.st.Get("collection", id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	c, err := collectionOf(d)
	if err != nil {
		return nil, err
	}
	reqs, err := s.st.List("request", id)
	if err != nil {
		return nil, err
	}
	for _, d := range reqs {
		r, err := requestOf(d)
		if err != nil {
			return nil, err
		}
		c.Requests = append(c.Requests, r)
	}
	return c, nil
}

func (s *Server) environments() ([]*model.Environment, error) {
	docs, err := s.st.List("environment", "")
	if err != nil {
		return nil, err
	}
	out := []*model.Environment{}
	for _, d := range docs {
		e, err := environmentOf(d)
		if err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, nil
}

func (s *Server) environment(id string) (*model.Environment, error) {
	if id == "" {
		return nil, nil
	}
	d, err := s.st.Get("environment", id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return environmentOf(d)
}

// globals are stored like an environment.
func (s *Server) globals() (*model.Environment, error) {
	d, err := s.st.Get("globals", "globals")
	if errors.Is(err, store.ErrNotFound) {
		return &model.Environment{ID: "globals", Variables: []model.KV{}}, nil
	} else if err != nil {
		return nil, err
	}
	return environmentOf(d)
}

const masked = "••••••••"

func maskVars(l []model.KV) {
	for i := range l {
		if l[i].Secret && l[i].Value != "" {
			l[i].Value = masked
		}
	}
}

var secretAuth = []string{"token", "password", "clientSecret", "secret", "secretKey", "privateKey", "value", "sessionToken"}

func maskAuth(a model.Auth) {
	for _, k := range secretAuth {
		if v := a.S(k); v != "" && !strings.HasPrefix(v, "{{") {
			a[k] = masked
		}
	}
}

func maskCollection(c *model.Collection) {
	maskVars(c.Variables)
	maskAuth(c.Auth)
	for _, r := range c.Requests {
		maskAuth(r.Auth)
	}
}

func (s *Server) workspace(c *call) (any, error) {
	cols, err := s.collections()
	if err != nil {
		return nil, err
	}
	envs, err := s.environments()
	if err != nil {
		return nil, err
	}
	g, err := s.globals()
	if err != nil {
		return nil, err
	}
	set, err := s.settingsFor(c.user)
	if err != nil {
		return nil, err
	}
	presets, err := s.raw("preset")
	if err != nil {
		return nil, err
	}
	if !c.user.Can(store.Editor) {
		for _, x := range cols {
			maskCollection(x)
		}
		for _, x := range envs {
			maskVars(x.Variables)
		}
		maskVars(g.Variables)
	}
	return ok{"collections": cols, "environments": envs, "globals": g.Variables, "globalsRev": g.Rev, "settings": set, "presets": presets}, nil
}

func (s *Server) raw(kind string) ([]json.RawMessage, error) {
	docs, err := s.st.List(kind, "")
	out := []json.RawMessage{}
	for _, d := range docs {
		out = append(out, d.Body)
	}
	return out, err
}

/* ---------------------------------------------------------------- writing */

func body(v any) []byte {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err) // only plain data types are stored
	}
	return b
}

func collectionPut(c *model.Collection, by string, rev int64) store.Put {
	x := *c
	x.Rev, x.Requests = 0, nil
	return store.Put{Kind: "collection", ID: c.ID, Name: c.Name, By: by, Rev: rev, Body: body(&x)}
}

func requestPut(col string, r *model.Request, by string, rev int64) store.Put {
	x := *r
	x.Rev = 0
	return store.Put{Kind: "request", ID: r.ID, Parent: col, Name: r.Name, By: by, Rev: rev, Body: body(&x)}
}

func environmentPut(e *model.Environment, by string, rev int64) store.Put {
	x := *e
	x.Rev = 0
	return store.Put{Kind: "environment", ID: e.ID, Name: e.Name, By: by, Rev: rev, Body: body(&x)}
}

func collectionPuts(c *model.Collection, by string) []store.Put {
	out := []store.Put{collectionPut(c, by, 0)}
	for _, r := range c.Requests {
		out = append(out, requestPut(c.ID, r, by, 0))
	}
	return out
}

var goodID = regexp.MustCompile(`^[\w.:-]{1,100}$`)

func (s *Server) changed(c *call) {
	s.hub.emit("", "workspace-changed", ok{"what": "all", "by": c.r.Header.Get("X-Client")})
}

func (s *Server) saveCollection(c *call, col *model.Collection) (any, error) {
	docs, err := s.st.PutAll(collectionPuts(col, c.user.Name))
	if err != nil {
		return nil, err
	}
	col.Rev = docs[0].Rev
	for i, r := range col.Requests {
		r.Rev = docs[i+1].Rev
	}
	s.changed(c)
	return col, nil
}

func (s *Server) createCollection(c *call) (any, error) {
	col := &model.Collection{}
	if err := c.read(col); err != nil {
		return nil, err
	}
	return s.saveCollection(c, col.FreshIDs())
}

// putCollection changes name, description, variables, auth and scripts. Requests have their own address.
func (s *Server) putCollection(c *call) (any, error) {
	cur, err := s.collection(c.id())
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, model.Errf(404, "Collection not found")
	}
	reqs := cur.Requests
	// the maps and lists must be replaced, not merged
	var in struct {
		*model.Collection
		Variables *[]model.KV `json:"variables"`
		Auth      *model.Auth `json:"auth"`
		Rev       int64       `json:"rev"`
		Requests  any         `json:"requests"`
	}
	in.Collection = cur
	if err := c.read(&in); err != nil {
		return nil, err
	}
	if in.Variables != nil {
		cur.Variables = *in.Variables
	}
	if in.Auth != nil {
		cur.Auth = *in.Auth
	}
	cur.ID, cur.Requests = c.id(), reqs
	d, err := s.st.Put(collectionPut(cur.Normalize(), c.user.Name, in.Rev))
	if err != nil {
		return nil, err
	}
	cur.Rev = d.Rev
	s.changed(c)
	return cur, nil
}

func (s *Server) deleteCollection(c *call) (any, error) {
	col, err := s.collection(c.id())
	if err != nil {
		return nil, err
	}
	if col == nil {
		return nil, store.ErrNotFound
	}
	if err := s.st.Delete("collection", col.ID, col.Name, c.user.Name, "request"); err != nil {
		return nil, err
	}
	s.changed(c)
	return nil, nil
}

func (s *Server) duplicateCollection(c *call) (any, error) {
	col, err := s.collection(c.id())
	if err != nil {
		return nil, err
	}
	if col == nil {
		return nil, store.ErrNotFound
	}
	col.Name += " (copy)"
	return s.saveCollection(c, col.FreshIDs())
}

func (s *Server) putRequest(c *call) (any, error) {
	r := &model.Request{}
	if err := c.read(r); err != nil {
		return nil, err
	}
	if r.ID = c.r.PathValue("rid"); !goodID.MatchString(r.ID) {
		return nil, model.Errf(400, "Invalid request id")
	}
	if _, err := s.st.Get("collection", c.id()); err != nil {
		return nil, err
	}
	if d, err := s.st.Get("request", r.ID); err == nil && d.Parent != c.id() {
		return nil, model.Errf(400, "This request belongs to another collection")
	}
	p := requestPut(c.id(), r.Normalize(), c.user.Name, r.Rev)
	p.After = c.query("after")
	d, err := s.st.Put(p)
	if err != nil {
		return nil, err
	}
	r.Rev = d.Rev
	s.changed(c)
	return r, nil
}

func (s *Server) deleteRequest(c *call) (any, error) {
	d, err := s.st.Get("request", c.r.PathValue("rid"))
	if err != nil {
		return nil, err
	}
	if d.Parent != c.id() {
		return nil, store.ErrNotFound
	}
	r, err := requestOf(d)
	if err != nil {
		return nil, err
	}
	if err := s.st.Delete("request", r.ID, r.Name, c.user.Name, ""); err != nil {
		return nil, err
	}
	s.changed(c)
	return nil, nil
}

func (s *Server) envChanged(c *call) {
	s.hub.emit("", "workspace-changed", ok{"what": "environments", "by": c.r.Header.Get("X-Client")})
}

func (s *Server) createEnvironment(c *call) (any, error) {
	e := &model.Environment{}
	if err := c.read(e); err != nil {
		return nil, err
	}
	if e.ID = model.UUID(); e.Name == "" {
		e.Name = "New environment"
	}
	return s.saveEnvironment(c, e, 0)
}

func (s *Server) saveEnvironment(c *call, e *model.Environment, rev int64) (any, error) {
	if e.Variables == nil {
		e.Variables = []model.KV{}
	}
	d, err := s.st.Put(environmentPut(e, c.user.Name, rev))
	if err != nil {
		return nil, err
	}
	e.Rev = d.Rev
	s.envChanged(c)
	return e, nil
}

func (s *Server) putEnvironment(c *call) (any, error) {
	cur, err := s.environment(c.id())
	if err != nil {
		return nil, err
	}
	if cur == nil {
		return nil, model.Errf(404, "Environment not found")
	}
	in := &model.Environment{Name: cur.Name}
	if err := c.read(in); err != nil {
		return nil, err
	}
	if in.ID = cur.ID; in.Variables == nil {
		in.Variables = cur.Variables
	}
	return s.saveEnvironment(c, in, in.Rev)
}

func (s *Server) deleteEnvironment(c *call) (any, error) {
	e, err := s.environment(c.id())
	if err != nil {
		return nil, err
	}
	if e == nil {
		return nil, store.ErrNotFound
	}
	if err := s.st.Delete("environment", e.ID, e.Name, c.user.Name, ""); err != nil {
		return nil, err
	}
	s.envChanged(c)
	return nil, nil
}

func globalsPut(vars []model.KV, by string, rev int64) store.Put {
	return store.Put{Kind: "globals", ID: "globals", Name: "Globals", By: by, Rev: rev, Body: body(&model.Environment{ID: "globals", Name: "Globals", Variables: vars})}
}

// putGlobals takes a list, as the Node version did, or {variables, rev}, which also detects conflicts.
func (s *Server) putGlobals(c *call) (any, error) {
	var raw json.RawMessage
	if err := c.read(&raw); err != nil {
		return nil, err
	}
	var in struct {
		Variables []model.KV `json:"variables"`
		Rev       int64      `json:"rev"`
	}
	list := strings.HasPrefix(strings.TrimSpace(string(raw)), "[")
	var err error
	if list {
		err = json.Unmarshal(raw, &in.Variables)
	} else {
		err = json.Unmarshal(raw, &in)
	}
	if err != nil {
		return nil, model.Errf(400, "Invalid variables: %v", err)
	}
	if in.Variables == nil {
		in.Variables = []model.KV{}
	}
	d, err := s.st.Put(globalsPut(in.Variables, c.user.Name, in.Rev))
	if err != nil {
		return nil, err
	}
	s.envChanged(c)
	if list {
		return in.Variables, nil
	}
	return ok{"variables": in.Variables, "rev": d.Rev}, nil
}

/* ------------------------------------------------------- change history */

var versioned = []string{"collection", "request", "environment", "globals", "suite"}

func (s *Server) revisions(c *call) (any, error) {
	if k := c.query("kind"); k != "" && !slices.Contains(versioned, k) {
		return nil, model.Errf(400, "Unknown kind %s", k)
	}
	list, err := s.st.Revisions(c.query("kind"), c.query("id"), 500)
	return slices.DeleteFunc(list, func(r store.Revision) bool { return !slices.Contains(versioned, r.Kind) }), err
}

func (s *Server) revisionOf(c *call) (*store.Revision, error) {
	n, err := strconv.ParseInt(c.r.PathValue("n"), 10, 64)
	if err != nil {
		return nil, store.ErrNotFound
	}
	r, err := s.st.Revision(n)
	if err == nil && !slices.Contains(versioned, r.Kind) {
		err = store.ErrNotFound
	}
	return r, err
}

func (s *Server) revision(c *call) (any, error) {
	r, err := s.revisionOf(c)
	if err != nil {
		return nil, err
	}
	d := &store.Doc{ID: r.ID, Rev: r.Rev, Body: r.Body}
	var v any
	viewer := !c.user.Can(store.Editor)
	switch r.Kind {
	case "collection":
		var x *model.Collection
		if x, err = collectionOf(d); err == nil && viewer {
			maskCollection(x)
		}
		v = x
	case "request":
		var x *model.Request
		if x, err = requestOf(d); err == nil && viewer {
			maskAuth(x.Auth)
		}
		v = x
	case "suite":
		x := &Suite{}
		err = json.Unmarshal(r.Body, x)
		v = x
	default:
		var x *model.Environment
		if x, err = environmentOf(d); err == nil && viewer {
			maskVars(x.Variables)
		}
		v = x
	}
	return ok{"revision": r, "content": v}, err
}

// restore brings back an old state, or something that was deleted. The present state stays in the history.
func (s *Server) restore(c *call) (any, error) {
	r, err := s.revisionOf(c)
	if err != nil {
		return nil, err
	}
	puts := []store.Put{{Kind: r.Kind, ID: r.ID, Parent: r.Parent, Name: r.Name, By: c.user.Name, Body: r.Body}}
	if r.Kind == "request" {
		if _, err := s.st.Get("collection", r.Parent); err != nil {
			return nil, model.Errf(409, "The collection of this request was deleted. Restore the collection first.")
		}
	}
	if r.Kind == "collection" && r.Action == "deleted" {
		if _, err := s.st.Get("collection", r.ID); errors.Is(err, store.ErrNotFound) {
			ns, err := s.st.DeletedWith(r)
			if err != nil {
				return nil, err
			}
			for _, n := range ns {
				x, err := s.st.Revision(n)
				if err != nil {
					return nil, err
				}
				q, err := requestOf(&store.Doc{ID: x.ID, Body: x.Body})
				if err != nil {
					return nil, err
				}
				puts = append(puts, store.Put{Kind: x.Kind, ID: x.ID, Parent: x.Parent, Name: q.Name, By: c.user.Name, Body: x.Body})
			}
		}
	}
	if _, err := s.st.PutAll(puts); err != nil {
		return nil, err
	}
	s.changed(c)
	s.hub.emit("", "suites-changed", ok{})
	return ok{"ok": true, "restored": len(puts)}, nil
}

/* ---------------------------------------------------------------- cleanup */

func (s *Server) storage(*call) (any, error) {
	u, size, err := s.st.Usage()
	if n, bytes, oldest := s.files.Usage(); n > 0 {
		u = append(u, store.Usage{Kind: "file", Count: n, Bytes: bytes, Oldest: oldest.UnixMilli()})
	}
	return ok{"usage": u, "bytes": size, "dataDir": s.cfg.DataDir}, err
}

var cleanable = []string{"history", "run", "test", "callback", "revisions", "file"}

// cleanup deletes what is older than the given number of days; 0 means everything. dryRun only counts.
func (s *Server) cleanup(c *call) (any, error) {
	var b struct {
		Kinds  []string
		Days   *int
		DryRun bool
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if len(b.Kinds) == 0 || b.Days == nil || *b.Days < 0 {
		return nil, model.Errf(400, "Say what to delete (kinds) and the age in days")
	}
	out := map[string]int64{}
	before := time.Now().AddDate(0, 0, -*b.Days).UnixMilli() + 1
	for _, k := range b.Kinds {
		if !slices.Contains(cleanable, k) {
			return nil, model.Errf(400, "%s cannot be cleaned up", k)
		}
		var n int64
		var err error
		p := store.Prune{Kind: k, Before: before}
		switch {
		case k == "file":
			n = s.files.DeleteOlder(time.UnixMilli(before), b.DryRun)
		case k == "revisions" && b.DryRun:
			n, err = s.st.CountRevisions(before)
		case k == "revisions":
			n, err = s.st.DeleteRevisions(before)
		case b.DryRun:
			n, err = s.st.CountEntries(p)
		default:
			n, err = s.st.DeleteEntries(p)
		}
		if err != nil {
			return nil, err
		}
		out[k] = n
	}
	if !b.DryRun {
		if err := s.st.Compact(); err != nil {
			return nil, err
		}
		s.hub.emit("", "history-changed", ok{})
		s.hub.emit("", "runs-changed", ok{})
		s.hub.emit("", "tests-changed", ok{})
		s.rcv.rec.recount()
		s.hub.emit("", "bins-changed", ok{})
	}
	_, size, err := s.st.Usage()
	return ok{"deleted": out, "dryRun": b.DryRun, "bytes": size}, err
}
