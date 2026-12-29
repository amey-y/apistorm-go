package server

import (
	"strings"
	"testing"

	"apistorm/internal/store"
)

// A half-filled login must not stop the server: the name defaults to admin, a missing password is generated.
func TestLoginSetup(t *testing.T) {
	for _, x := range []struct {
		what, host, user, pass string
		want                   string // the administrator
		generated, open        bool
	}{
		{"nothing, own computer", "127.0.0.1", "", "", "", false, true},
		{"nothing, network", "0.0.0.0", "", "", "admin", true, false},
		{"only a password", "0.0.0.0", "", "correct horse", "admin", false, false},
		{"only a name", "0.0.0.0", "boss", "", "boss", true, false},
		{"both", "127.0.0.1", "boss", "correct horse", "boss", false, false},
	} {
		st, err := store.Open(t.TempDir(), "")
		if err != nil {
			t.Fatal(err)
		}
		logged := ""
		s := &Server{st: st, cfg: Config{Host: x.host, User: x.user, Password: x.pass, Log: func(m string) { logged += m }}}
		check := func(step string) {
			t.Helper()
			if err := s.setupUsers(); err != nil {
				t.Fatalf("%s, %s: %v", x.what, step, err)
			}
			users, _ := st.Users()
			if x.want == "" && len(users) != 0 || x.want != "" && (len(users) != 1 || users[0].Name != x.want || users[0].Role != store.Admin) {
				t.Errorf("%s, %s: unexpected users %+v", x.what, step, users)
			}
			if s.open.Load() != x.open {
				t.Errorf("%s, %s: open = %v", x.what, step, s.open.Load())
			}
		}
		check("first start")
		if got := strings.Contains(logged, "Created the user \""+x.want+"\" with the password "); got != x.generated {
			t.Errorf("%s: generated = %v, log %q", x.what, got, logged)
		}
		pass := x.pass
		if x.generated {
			pass = strings.Fields(logged[strings.Index(logged, "the password ")+13:])[0]
		}
		logged = ""
		check("second start")
		if logged != "" {
			t.Errorf("%s: the second start made a password again", x.what)
		}
		if x.want != "" {
			if _, err := st.CheckPassword(x.want, pass); err != nil {
				t.Errorf("%s: login fails: %v", x.what, err)
			}
			// a forgotten password: setting only the password later replaces it when the name is admin
			if x.want == "admin" {
				s.cfg.User, s.cfg.Password = "", "another horse"
				check("new password")
				if _, err := st.CheckPassword("admin", "another horse"); err != nil {
					t.Errorf("%s: the new password does not work: %v", x.what, err)
				}
			}
		}
		st.Close()
	}
}
