// Package server is the HTTP API behind the page and the command line.
package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/files"
	"apistorm/internal/live"
	"apistorm/internal/model"
	"apistorm/internal/store"
	"apistorm/internal/tmpl"
)

type Config struct {
	Host, CBHost string
	Port, CBPort int
	DataDir      string
	Secret       string // encrypts the data; empty uses a key file
	User         string // creates or updates this administrator
	Password     string
	Instance     string // shown in the page, so that several instances are not mixed up
	Color        string
	PublicURL    string // address behind a reverse proxy
	Headless     bool   // for one command: no schedules, no cleanup, no examples
	Key          string // a token that works without a user, for the process itself
	MetricsToken string // file with a token that only opens /metrics; created when missing
	CallbackBase string // how others reach the callback receiver; empty takes the setting
	Web          fs.FS
	Log          func(string)
}

type Server struct {
	cfg     Config
	st      *store.Store
	hub     *hub
	tokens  *engine.Tokens
	http    *http.Server
	ln      net.Listener
	mux     *http.ServeMux
	csrf    *http.CrossOriginProtection
	logins  *logins
	open    atomic.Bool // nobody has to log in: local use without users
	varsMu  sync.Mutex  // variables changed by responses
	sends   sync.Map    // clientId -> context.CancelFunc
	stop    context.CancelFunc
	life    context.Context // ends when the server closes
	jobs    jobs
	runs    *runs
	rcv     *receivers
	sched   *scheduler
	traffic *traffic
	files   *files.Manager
	smpp    *smppHub
	live    *live.Manager
	scraper string // the token for /metrics
	tested  testStats
	unlock  func()

	filesDone chan struct{}
}

var local = &store.User{ID: "local", Name: "local", Role: store.Admin}

func loopback(h string) bool {
	if h == "localhost" {
		return true
	}
	ip := net.ParseIP(strings.Trim(h, "[]"))
	return ip != nil && ip.IsLoopback()
}

// Start opens the data and listens. Port 0 picks a free one.
func Start(cfg Config) (*Server, error) {
	if cfg.Host == "" {
		cfg.Host = "127.0.0.1"
	}
	if cfg.CBHost == "" {
		cfg.CBHost = "127.0.0.1"
	}
	if cfg.Log == nil {
		cfg.Log = func(string) {}
	}
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	unlock, err := lockDir(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.DataDir, cfg.Secret)
	if err != nil {
		unlock()
		return nil, err
	}
	s := &Server{cfg: cfg, st: st, hub: newHub(), mux: http.NewServeMux(), csrf: http.NewCrossOriginProtection(), logins: newLogins(), jobs: jobs{m: map[string]*job{}}, traffic: newTraffic(), unlock: unlock}
	s.runs = &runs{s: s, m: map[string]*liveRun{}}
	s.sched = &scheduler{s: s, m: map[string]*Schedule{}, busy: map[string]int{}}
	fail := func(err error) (*Server, error) {
		if s.rcv != nil {
			s.rcv.close()
		}
		st.Close()
		unlock()
		return nil, err
	}
	if err := s.setupUsers(); err != nil {
		return fail(err)
	}
	if err := s.firstStart(); err != nil {
		return fail(err)
	}
	if err := s.loadTokens(); err != nil {
		return fail(err)
	}
	if s.scraper, err = scraperToken(cfg.MetricsToken); err != nil {
		return fail(err)
	}
	if cfg.PublicURL != "" {
		u, err := url.Parse(cfg.PublicURL)
		if err != nil || u.Host == "" {
			return fail(fmt.Errorf("the public URL %q is not valid", cfg.PublicURL))
		}
		if err := s.csrf.AddTrustedOrigin(u.Scheme + "://" + u.Host); err != nil {
			return fail(err)
		}
	}
	if err := s.startReceivers(); err != nil {
		return fail(err)
	}
	if err := s.startFiles(); err != nil {
		return fail(err)
	}
	if !cfg.Headless {
		if err := s.sched.load(true); err != nil {
			return fail(err)
		}
	}
	if s.ln, err = net.Listen("tcp", net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))); err != nil {
		return fail(fmt.Errorf("port %d cannot be used: %w. Choose another one with --port", cfg.Port, err))
	}
	s.cfg.Port = s.ln.Addr().(*net.TCPAddr).Port
	ctx, cancel := context.WithCancel(context.Background())
	s.stop, s.life = cancel, ctx
	if err := s.startSMPP(); err != nil {
		cancel()
		s.ln.Close()
		return fail(err)
	}
	s.live = live.New(ctx, func(user string, u live.Update) { s.hub.emit(user, "session", u) }, s.hub.online)
	s.routes()
	s.filesDone = make(chan struct{})
	go func() { s.files.Run(ctx); close(s.filesDone) }()
	s.http = &http.Server{Handler: s, ReadHeaderTimeout: 15 * time.Second, IdleTimeout: 2 * time.Minute, BaseContext: func(net.Listener) context.Context { return ctx }}
	go func() {
		if err := s.http.Serve(s.ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			cfg.Log("the server stopped: " + err.Error())
		}
	}()
	go s.trafficLoop()
	if !cfg.Headless {
		go s.cleanupLoop(ctx)
		go s.sched.loop()
	}
	return s, nil
}

func (s *Server) Addr() string { return s.ln.Addr().String() }

// URL is where a browser on this computer finds the page.
func (s *Server) URL() string { return "http://localhost:" + strconv.Itoa(s.cfg.Port) }

func (s *Server) NeedsLogin() bool { return !s.open.Load() }

func (s *Server) Close() {
	s.stop()          // ends event streams, running sends and tests
	s.sched.mu.Lock() // whoever holds these has either started its work or will see that the server is closing
	s.sched.mu.Unlock()
	s.runs.mu.Lock()
	s.runs.mu.Unlock()
	s.jobs.wg.Wait()
	s.runs.wg.Wait()
	s.sched.wg.Wait()
	s.smpp.close() // first, so that mocks do not wait for reports
	s.rcv.close()
	<-s.filesDone
	s.live.Wait()
	s.hub.close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if s.http.Shutdown(ctx) != nil {
		s.http.Close()
	}
	s.st.Close()
	s.unlock()
}

/* --------------------------------------------------------------- requests */

// call is one API request with the user who makes it.
type call struct {
	w    http.ResponseWriter
	r    *http.Request
	user *store.User
	sent bool // the handler wrote the reply itself
}

const maxBody = 64 << 20

func (c *call) read(v any) error {
	b, err := io.ReadAll(http.MaxBytesReader(c.w, c.r.Body, maxBody))
	if err != nil {
		return model.Errf(413, "The request is larger than 64 MB")
	}
	if len(b) == 0 {
		b = []byte("{}")
	}
	if err := model.Decode(b, v); err != nil {
		return model.Errf(400, "Invalid JSON: %v", err)
	}
	return nil
}

func (c *call) id() string            { return c.r.PathValue("id") }
func (c *call) query(k string) string { return c.r.URL.Query().Get(k) }

var unsafeName = regexp.MustCompile(`[^\w.-]+`)

func (c *call) download(name, contentType, content string) {
	c.sent = true
	h := c.w.Header()
	h.Set("Content-Type", contentType+"; charset=utf-8")
	h.Set("Content-Disposition", `attachment; filename="`+unsafeName.ReplaceAllString(name, "_")+`"`)
	_, _ = io.WriteString(c.w, content)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	e := json.NewEncoder(w)
	e.SetEscapeHTML(false)
	_ = e.Encode(v)
}

type ok map[string]any

func (s *Server) route(pattern, role string, fn func(*call) (any, error)) {
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		c := &call{w: w, r: r}
		if role != "" {
			if c.user = s.userOf(r); c.user == nil {
				writeJSON(w, 401, ok{"error": "Please log in", "login": true})
				return
			}
			if !c.user.Can(role) {
				writeJSON(w, 403, ok{"error": "Your role (" + c.user.Role + ") does not allow this. It needs the role " + role + "."})
				return
			}
		}
		out, err := fn(c)
		if c.sent {
			return
		}
		if err != nil {
			s.fail(w, r, err)
			return
		}
		if out == nil {
			out = ok{"ok": true}
		}
		writeJSON(w, 200, out)
	})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	var me *model.Error
	var conflict *store.ErrConflict
	var ask *needsConfirmation
	switch {
	case errors.As(err, &ask):
		out := ok{"error": ask.msg}
		maps.Copy(out, ask.details)
		writeJSON(w, 409, out)
	case errors.As(err, &me):
		writeJSON(w, me.Status, ok{"error": me.Msg})
	case errors.As(err, &conflict):
		out := ok{"error": conflict.Error(), "conflict": true}
		if d := conflict.Current; d != nil {
			out["by"], out["at"], out["rev"] = d.By, d.At, d.Rev
			out["current"] = json.RawMessage(d.Body)
		} else {
			out["deleted"] = true
		}
		writeJSON(w, 409, out)
	case errors.Is(err, store.ErrNotFound):
		writeJSON(w, 404, ok{"error": "This no longer exists"})
	default:
		s.cfg.Log(r.Method + " " + r.URL.Path + ": " + err.Error())
		writeJSON(w, 500, ok{"error": err.Error()})
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("Cache-Control", "no-store")
	// Without a login any web page could reach this server through a DNS name that points to 127.0.0.1.
	if s.open.Load() {
		if host, _, err := net.SplitHostPort(r.Host); !loopback(host) && (err == nil || !loopback(r.Host)) {
			http.Error(w, "Forbidden host", http.StatusForbidden)
			return
		}
	}
	if err := s.csrf.Check(r); err != nil {
		writeJSON(w, 403, ok{"error": "Requests from other web sites are not allowed. Behind a proxy set APISTORM_PUBLIC_URL."})
		return
	}
	s.mux.ServeHTTP(w, r)
}

const pagePolicy = "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data: blob: http: https:; frame-ancestors 'none'; base-uri 'none'; object-src 'none'; form-action 'self'"

func (s *Server) routes() {
	files := http.FileServerFS(s.cfg.Web)
	s.mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Security-Policy", pagePolicy)
		w.Header().Set("Cache-Control", "no-cache")
		files.ServeHTTP(w, r)
	})
	s.mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 404, ok{"error": "Not found"}) })
	s.mux.HandleFunc("GET /oauth2/callback", s.oauthCallback)
	s.mux.HandleFunc("GET /api/events", s.events)

	s.route("GET /api/health", "", func(*call) (any, error) { return ok{"ok": true, "version": engine.Version}, nil })
	s.route("GET /api/info", store.Viewer, s.info)
	s.route("GET /api/workspace", store.Viewer, s.workspace)
	s.route("PUT /api/settings", store.Viewer, s.putSettings) // checks the role per setting

	s.route("POST /api/collections", store.Editor, s.createCollection)
	s.route("PUT /api/collections/{id}", store.Editor, s.putCollection)
	s.route("DELETE /api/collections/{id}", store.Editor, s.deleteCollection)
	s.route("POST /api/collections/{id}/duplicate", store.Editor, s.duplicateCollection)
	s.route("PUT /api/collections/{id}/requests/{rid}", store.Editor, s.putRequest)
	s.route("DELETE /api/collections/{id}/requests/{rid}", store.Editor, s.deleteRequest)
	s.route("POST /api/environments", store.Editor, s.createEnvironment)
	s.route("PUT /api/environments/{id}", store.Editor, s.putEnvironment)
	s.route("DELETE /api/environments/{id}", store.Editor, s.deleteEnvironment)
	s.route("PUT /api/globals", store.Editor, s.putGlobals)
	s.route("GET /api/revisions", store.Viewer, s.revisions)
	s.route("GET /api/revisions/{n}", store.Viewer, s.revision)
	s.route("POST /api/revisions/{n}/restore", store.Editor, s.restore)

	s.route("GET /api/history", store.Viewer, s.history)
	s.route("GET /api/history/{id}", store.Viewer, s.historyItem)
	s.route("DELETE /api/history", store.Viewer, s.clearHistory)
	s.route("DELETE /api/history/{id}", store.Viewer, s.clearHistory)

	s.route("POST /api/send", store.Editor, s.send)
	s.route("POST /api/send/cancel", store.Editor, s.cancelSend)
	s.route("POST /api/preview", store.Editor, s.preview)
	s.route("POST /api/codegen", store.Editor, s.codegen)
	s.route("POST /api/parse-curl", store.Editor, s.parseCurl)
	s.route("POST /api/import", store.Editor, s.importText)
	s.route("GET /api/export/collection/{id}", store.Viewer, s.exportCollection)
	s.route("GET /api/export/environment/{id}", store.Viewer, s.exportEnvironment)
	s.route("GET /api/export/workspace", store.Admin, s.exportWorkspace)

	s.route("POST /api/oauth2/token", store.Editor, s.oauthToken)
	s.route("POST /api/oauth2/authorize", store.Editor, s.oauthAuthorize)
	s.route("DELETE /api/oauth2/tokens", store.Editor, func(*call) (any, error) { s.tokens.Clear(); return nil, nil })
	s.route("DELETE /api/oauth2/tokens/{key}", store.Editor, func(c *call) (any, error) { s.tokens.Delete(c.r.PathValue("key")); return nil, nil })

	s.route("GET /api/session", "", s.session)
	s.route("POST /api/login", "", s.login)
	s.route("POST /api/logout", "", s.logout)
	s.route("PUT /api/me/password", store.Viewer, s.changePassword)
	s.route("GET /api/me/tokens", store.Viewer, s.listTokens)
	s.route("POST /api/me/tokens", store.Viewer, s.createToken)
	s.route("DELETE /api/me/tokens/{id}", store.Viewer, s.deleteToken)
	s.route("GET /api/users", store.Admin, func(*call) (any, error) { return s.st.Users() })
	s.route("POST /api/users", store.Admin, s.createUser)
	s.route("PUT /api/users/{id}", store.Admin, s.updateUser)
	s.route("DELETE /api/users/{id}", store.Admin, s.deleteUser)

	s.testRoutes()
	s.hookRoutes()
	s.runRoutes()
	s.scheduleRoutes()
	s.trafficRoutes()
	s.fileRoutes()
	s.smppRoutes()
	s.liveRoutes()
	s.metricsRoute()

	s.route("GET /api/storage", store.Admin, s.storage)
	s.route("POST /api/storage/cleanup", store.Admin, s.cleanup)
}

// features tells the page which views and protocols this server offers.
var features = []string{"tests", "loadtest", "runs", "callbacks", "mocks", "schedules", "monitor", "smpp", "generator", "ws", "sse", "grpc"}

func (s *Server) info(c *call) (any, error) {
	set, err := s.settings()
	if err != nil {
		return nil, err
	}
	run := model.DefaultRun()
	return ok{"version": engine.Version, "uiPort": s.cfg.Port, "callbackPort": s.cfg.CBPort, "callbackHost": s.cfg.CBHost, "callbackBase": s.callbackBase(set)(""), "dataDir": s.cfg.DataDir,
		"dynamicVars": tmpl.Help(), "codegenLangs": languages, "runDefaults": run, "auth": s.NeedsLogin(), "docker": os.Getenv("APISTORM_DOCKER") != "", "scriptsEnabled": engine.ScriptsEnabled,
		"jwtAlgorithms": engine.JWTAlgorithms, "features": features, "callbackError": s.rcv.cbErr, "user": c.user, "instance": s.cfg.Instance, "color": s.cfg.Color}, nil
}

/* ----------------------------------------------------------------- events */

type client struct {
	user string
	ch   chan []byte
	once sync.Once
}

func (c *client) end() { c.once.Do(func() { close(c.ch) }) }

type hub struct {
	mu sync.Mutex
	m  map[*client]bool
}

func newHub() *hub { return &hub{m: map[*client]bool{}} }

// emit sends an event to one user, or to everybody when user is empty.
func (h *hub) emit(user, event string, data any) {
	b, err := json.Marshal(data)
	if err != nil {
		return
	}
	msg := []byte("event: " + event + "\ndata: " + string(b) + "\n\n")
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.m {
		if user != "" && c.user != user {
			continue
		}
		select {
		case c.ch <- msg:
		default: // too slow: end the stream, the page reconnects and loads everything again
			delete(h.m, c)
			c.end()
		}
	}
}

func (h *hub) online(user string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.m {
		if c.user == user {
			return true
		}
	}
	return false
}

// drop ends the streams of a user, or all of them.
func (h *hub) drop(user string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for c := range h.m {
		if user == "" || c.user == user {
			delete(h.m, c)
			c.end()
		}
	}
}

func (h *hub) close() { h.drop("") }

func (s *Server) events(w http.ResponseWriter, r *http.Request) {
	u := s.userOf(r)
	if u == nil {
		writeJSON(w, 401, ok{"error": "Please log in", "login": true})
		return
	}
	c := &client{user: u.ID, ch: make(chan []byte, 256)}
	s.hub.mu.Lock()
	s.hub.m[c] = true
	s.hub.mu.Unlock()
	defer func() {
		s.hub.mu.Lock()
		delete(s.hub.m, c)
		s.hub.mu.Unlock()
	}()
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	rc := http.NewResponseController(w)
	write := func(b []byte) bool {
		_ = rc.SetWriteDeadline(time.Now().Add(20 * time.Second))
		_, err := w.Write(b)
		return err == nil && rc.Flush() == nil
	}
	if !write([]byte(": connected\n\n")) {
		return
	}
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case b, more := <-c.ch:
			if !more || !write(b) {
				return
			}
		case <-ping.C:
			if !write([]byte(": ping\n\n")) {
				return
			}
		}
	}
}
