package server

import (
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"apistorm/internal/model"
	"apistorm/internal/store"
	"apistorm/internal/tmpl"
)

const sessionLife = 30 * 24 * time.Hour

// logins slows down guessing and remembers recent Basic logins, because checking a password is slow on purpose.
type logins struct {
	mu    sync.Mutex
	fails map[string]*failure
	good  map[[32]byte]basicOK
	slots chan struct{}
}

type failure struct {
	n     int
	until time.Time
}

type basicOK struct {
	user  *store.User
	until time.Time
}

func newLogins() *logins {
	return &logins{fails: map[string]*failure{}, good: map[[32]byte]basicOK{}, slots: make(chan struct{}, 4)}
}

func (l *logins) wait(key string) time.Duration {
	l.mu.Lock()
	defer l.mu.Unlock()
	if f := l.fails[key]; f != nil {
		return time.Until(f.until)
	}
	return 0
}

func (l *logins) result(key string, good bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if good {
		delete(l.fails, key)
		return
	}
	now := time.Now()
	if len(l.fails) > 10_000 {
		for k, f := range l.fails {
			if now.Sub(f.until) > 15*time.Minute {
				delete(l.fails, k)
			}
		}
	}
	f := l.fails[key]
	if f == nil || now.Sub(f.until) > 15*time.Minute {
		f = &failure{until: now}
		l.fails[key] = f
	}
	f.n++
	f.until = now
	if f.n >= 5 { // 5 s, 10 s, 20 s, up to 5 minutes
		f.until = now.Add(min(5*time.Second<<min(f.n-5, 10), 5*time.Minute))
	}
}

func (l *logins) forget() {
	l.mu.Lock()
	clear(l.good)
	l.mu.Unlock()
}

// check verifies a name and password. The limit counts per address and name.
func (s *Server) check(r *http.Request, name, password string) (*store.User, error) {
	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	key := ip + " " + strings.ToLower(name)
	if d := s.logins.wait(key); d > 0 {
		return nil, model.Errf(429, "Too many failed logins. Try again in %d seconds.", int(d.Seconds())+1)
	}
	s.logins.slots <- struct{}{}
	u, err := s.st.CheckPassword(name, password)
	<-s.logins.slots
	s.logins.result(key, err == nil)
	if err != nil {
		return nil, model.Errf(401, "%v", err)
	}
	return u, nil
}

// cookies are shared by all ports of a host, so the name contains the port: several instances can run side by side
func (s *Server) cookie() string { return "apistorm_" + strconv.Itoa(s.cfg.Port) }

func (s *Server) userOf(r *http.Request) *store.User {
	if s.open.Load() {
		return local
	}
	if h := r.Header.Get("Authorization"); h != "" {
		if t, found := strings.CutPrefix(h, "Bearer "); found {
			if k := s.cfg.Key; k != "" && subtle.ConstantTimeCompare([]byte(k), []byte(t)) == 1 {
				return local
			}
			u, _ := s.st.UserByToken(strings.TrimSpace(t), "api")
			return u
		}
		name, pass, found := r.BasicAuth()
		if !found {
			return nil
		}
		k := sha256.Sum256([]byte(h))
		s.logins.mu.Lock()
		hit := s.logins.good[k]
		s.logins.mu.Unlock()
		if hit.user != nil && time.Now().Before(hit.until) {
			return hit.user
		}
		u, err := s.check(r, name, pass)
		if err != nil {
			return nil
		}
		s.logins.mu.Lock()
		if len(s.logins.good) > 1000 {
			clear(s.logins.good)
		}
		s.logins.good[k] = basicOK{u, time.Now().Add(5 * time.Minute)}
		s.logins.mu.Unlock()
		return u
	}
	c, err := r.Cookie(s.cookie())
	if err != nil {
		return nil
	}
	u, _ := s.st.UserByToken(c.Value, "session")
	return u
}

// setupUsers applies the configured login and decides whether the server may run without one.
func (s *Server) setupUsers() error {
	users, err := s.st.Users()
	if err != nil {
		return err
	}
	name, pass := s.cfg.User, s.cfg.Password
	// one of the two is enough: the name is "admin" unless set, a missing password is generated for the first user
	generated := pass == "" && len(users) == 0 && (name != "" || !loopback(s.cfg.Host))
	if generated {
		pass = store.NewSecret()[:16]
	}
	if pass == "" {
		name = ""
	} else if name == "" {
		name = "admin"
	}
	if name != "" {
		var have *store.User
		for _, u := range users {
			if strings.EqualFold(u.Name, name) {
				have = u
			}
		}
		if have == nil {
			_, err = s.st.CreateUser(name, store.Admin, pass)
		} else if _, bad := s.st.CheckPassword(name, pass); bad != nil {
			_, err = s.st.UpdateUser(have.ID, store.Admin, false, pass)
		}
		if err != nil {
			return err
		}
		if generated {
			s.cfg.Log("This server needs a login. Created the user \"" + name + "\" with the password " + pass + " (shown only once)")
		}
	}
	s.setOpen(len(users) == 0 && name == "")
	return nil
}

func (s *Server) setOpen(open bool) {
	s.open.Store(open)
	if !open {
		// environment variables of a shared server may hold secrets: only the ones meant for requests are readable
		tmpl.EnvAllowed = func(n string) bool { return strings.HasPrefix(n, "REQ_") }
	}
}

func (s *Server) session(c *call) (any, error) {
	return ok{"user": s.userOf(c.r), "login": s.NeedsLogin(), "instance": s.cfg.Instance, "color": s.cfg.Color}, nil
}

func (s *Server) startSession(c *call, u *store.User) error {
	t, err := s.st.NewToken(u.ID, "session", "", sessionLife)
	if err != nil {
		return err
	}
	secure := c.r.TLS != nil || strings.HasPrefix(s.cfg.PublicURL, "https://")
	http.SetCookie(c.w, &http.Cookie{Name: s.cookie(), Value: t, Path: "/", MaxAge: int(sessionLife.Seconds()), HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode})
	return nil
}

func (s *Server) login(c *call) (any, error) {
	var b struct{ Name, Password string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if s.open.Load() {
		return ok{"user": local}, nil
	}
	u, err := s.check(c.r, b.Name, b.Password)
	if err != nil {
		return nil, err
	}
	return ok{"user": u}, s.startSession(c, u)
}

func (s *Server) logout(c *call) (any, error) {
	if k, err := c.r.Cookie(s.cookie()); err == nil {
		s.st.DropToken(k.Value)
	}
	http.SetCookie(c.w, &http.Cookie{Name: s.cookie(), Path: "/", MaxAge: -1, HttpOnly: true})
	return nil, nil
}

func (s *Server) changePassword(c *call) (any, error) {
	var b struct{ Current, Password string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if s.open.Load() {
		return nil, model.Errf(400, "There is no login yet")
	}
	if _, err := s.check(c.r, c.user.Name, b.Current); err != nil {
		return nil, model.Errf(403, "The current password is wrong")
	}
	if b.Password == "" {
		return nil, model.Errf(400, "Enter a new password")
	}
	if _, err := s.st.UpdateUser(c.user.ID, c.user.Role, false, b.Password); err != nil {
		return nil, model.Errf(400, "%v", err)
	}
	s.logins.forget()
	return nil, s.startSession(c, c.user)
}

func (s *Server) listTokens(c *call) (any, error) { return s.st.APITokens(c.user.ID) }

func (s *Server) createToken(c *call) (any, error) {
	var b struct {
		Name string
		Days int
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	if s.open.Load() {
		return nil, model.Errf(400, "Tokens are not needed, because this server has no login")
	}
	if b.Name = strings.TrimSpace(b.Name); b.Name == "" || b.Days < 0 || b.Days > 3650 {
		return nil, model.Errf(400, "Enter a name and a lifetime between 0 (no limit) and 3650 days")
	}
	t, err := s.st.NewToken(c.user.ID, "api", b.Name, time.Duration(b.Days)*24*time.Hour)
	return ok{"token": t}, err
}

func (s *Server) deleteToken(c *call) (any, error) {
	return nil, s.st.DeleteAPIToken(c.user.ID, c.id())
}

func (s *Server) createUser(c *call) (any, error) {
	var b struct{ Name, Role, Password string }
	if err := c.read(&b); err != nil {
		return nil, err
	}
	first := s.open.Load()
	if first && b.Role != store.Admin {
		return nil, model.Errf(400, "The first user must be an administrator")
	}
	u, err := s.st.CreateUser(b.Name, b.Role, b.Password)
	if err != nil {
		return nil, model.Errf(400, "%v", err)
	}
	if first { // from now on everybody has to log in; what was done before belongs to this user
		s.setOpen(false)
		if err := s.st.Reown(local.ID, u.ID); err != nil {
			return nil, err
		}
		if d, err := s.st.Get("prefs", local.ID); err == nil {
			_, _ = s.st.Put(store.Put{Kind: "prefs", ID: u.ID, Body: d.Body, By: u.Name, Quiet: true})
		}
		s.hub.drop("")
		return u, s.startSession(c, u)
	}
	return u, nil
}

func (s *Server) updateUser(c *call) (any, error) {
	var b struct {
		Role, Password string
		Disabled       bool
	}
	if err := c.read(&b); err != nil {
		return nil, err
	}
	u, err := s.st.UpdateUser(c.id(), b.Role, b.Disabled, b.Password)
	if errors.Is(err, store.ErrNotFound) {
		return nil, err
	} else if err != nil {
		return nil, model.Errf(400, "%v", err)
	}
	s.logins.forget()
	s.hub.drop(u.ID)
	return u, nil
}

func (s *Server) deleteUser(c *call) (any, error) {
	if c.id() == c.user.ID {
		return nil, model.Errf(400, "You cannot delete yourself")
	}
	if err := s.st.DeleteUser(c.id()); errors.Is(err, store.ErrNotFound) {
		return nil, err
	} else if err != nil {
		return nil, model.Errf(400, "%v", err)
	}
	s.logins.forget()
	s.hub.drop(c.id())
	return nil, nil
}
