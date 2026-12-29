package store

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func open(t *testing.T, dir, key string) *Store {
	t.Helper()
	s, err := Open(dir, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func must[T any](v T, err error) func(*testing.T) T {
	return func(t *testing.T) T {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
}

func TestConflictsAndHistory(t *testing.T) {
	s := open(t, t.TempDir(), "")
	p := Put{Kind: "request", ID: "r1", Parent: "c1", Name: "Send", By: "ann", Body: []byte(`{"v":1}`)}
	d := must(s.Put(p))(t)
	p.Body, p.Rev = []byte(`{"v":2}`), d.Rev
	d2 := must(s.Put(p))(t)
	if d2.Rev != d.Rev+1 {
		t.Fatalf("rev %d after %d", d2.Rev, d.Rev)
	}
	// bob still has the first revision
	p.By, p.Body = "bob", []byte(`{"v":3}`)
	var c *ErrConflict
	if _, err := s.Put(p); !errors.As(err, &c) || c.Current.By != "ann" || string(c.Current.Body) != `{"v":2}` {
		t.Fatalf("lost update: %v", err)
	}
	if err := s.Delete("request", "r1", "Send", "ann", ""); err != nil {
		t.Fatal(err)
	}
	p.Rev = d2.Rev
	if _, err := s.Put(p); !errors.As(err, &c) || c.Current != nil {
		t.Fatalf("saving a deleted document: %v", err)
	}
	revs := must(s.Revisions("request", "r1", 10))(t)
	if len(revs) != 3 || revs[0].Action != "deleted" || revs[2].Action != "created" {
		t.Fatalf("history: %+v", revs)
	}
	if old := must(s.Revision(revs[2].N))(t); string(old.Body) != `{"v":1}` {
		t.Fatalf("old version: %s", old.Body)
	}
	p.Rev = 0
	if d := must(s.Put(p))(t); d.Rev <= revs[0].Rev {
		t.Fatalf("a restored document must not reuse revision numbers: %d", d.Rev)
	}
}

func TestConcurrentSavesLoseNothing(t *testing.T) {
	s := open(t, t.TempDir(), "")
	must(s.Put(Put{Kind: "x", ID: "n", By: "a", Body: []byte("0")}))(t)
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			for done := 0; done < 10; {
				d, err := s.Get("x", "n")
				if err != nil {
					t.Error(err)
					return
				}
				var n int
				fmt.Sscan(string(d.Body), &n)
				var c *ErrConflict
				_, err = s.Put(Put{Kind: "x", ID: "n", By: "a", Rev: d.Rev, Body: fmt.Append(nil, n+1)})
				if err == nil {
					done++
				} else if !errors.As(err, &c) {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if d := must(s.Get("x", "n"))(t); string(d.Body) != "80" {
		t.Fatalf("got %s, want 80", d.Body)
	}
	if r := must(s.Revisions("x", "n", 1000))(t); len(r) != keepRevisions {
		t.Fatalf("%d revisions kept", len(r))
	}
}

func TestOrderAndChildren(t *testing.T) {
	s := open(t, t.TempDir(), "")
	add := func(id, after string) {
		must(s.Put(Put{Kind: "request", ID: id, Parent: "c", After: after, Body: []byte("{}")}))(t)
	}
	add("a", "")
	add("b", "")
	add("c", "a")
	add("d", "b")
	order := func() (o string) {
		for _, d := range must(s.List("request", "c"))(t) {
			o += d.ID
		}
		return o
	}
	if order() != "acbd" {
		t.Fatal(order())
	}
	must(s.Put(Put{Kind: "collection", ID: "c", Body: []byte("{}")}))(t)
	if err := s.Delete("collection", "c", "C", "ann", "request"); err != nil {
		t.Fatal(err)
	}
	if order() != "" {
		t.Fatal("the requests are still there")
	}
	if _, err := s.PutAll([]Put{{Kind: "q", ID: "1", Body: []byte("{}")}, {Kind: "q", ID: "2", Rev: 9, Body: []byte("{}")}}); err == nil {
		t.Fatal("expected a conflict")
	}
	if l := must(s.List("q", "*"))(t); len(l) != 0 {
		t.Fatal("PutAll stored a part")
	}
}

func TestEncryption(t *testing.T) {
	dir := t.TempDir()
	s := open(t, dir, "")
	must(s.Put(Put{Kind: "env", ID: "e", Body: []byte("TOPSECRET-VALUE")}))(t)
	if err := s.AddEntry(Entry{Kind: "history", ID: "h", Body: []byte("TOPSECRET-VALUE"), Detail: []byte("TOPSECRET-VALUE")}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*"))
	for _, f := range files {
		b, _ := os.ReadFile(f)
		if bytes.Contains(b, []byte("TOPSECRET")) {
			t.Errorf("%s contains plain text", f)
		}
		if st, _ := os.Stat(f); st.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s is readable by others: %v", f, st.Mode())
		}
	}
	if _, err := Open(dir, "a completely different key"); err == nil || !strings.Contains(err.Error(), "another key") {
		t.Errorf("wrong key: %v", err)
	}
	os.Rename(filepath.Join(dir, "secret.key"), filepath.Join(dir, "moved"))
	if _, err := Open(dir, ""); err == nil || !strings.Contains(err.Error(), "is missing") {
		t.Errorf("a missing key must not be replaced silently: %v", err)
	}
	os.Rename(filepath.Join(dir, "moved"), filepath.Join(dir, "secret.key"))
	if d := must(open(t, dir, "").Get("env", "e"))(t); string(d.Body) != "TOPSECRET-VALUE" {
		t.Error("data lost")
	}
}

func TestCleanup(t *testing.T) {
	s := open(t, t.TempDir(), "")
	day := int64(24 * time.Hour / time.Millisecond)
	for i := range 10 {
		owner := []string{"ann", "bob"}[i%2]
		if err := s.AddEntry(Entry{Kind: "run", ID: fmt.Sprint(i), Owner: owner, At: now() - int64(10-i)*day, Body: []byte("{}"), Keep: i == 0}); err != nil {
			t.Fatal(err)
		}
	}
	old := Prune{Kind: "run", Before: now() - 5*day - 1000}
	if n := must(s.CountEntries(old))(t); n != 4 {
		t.Fatalf("would delete %d", n)
	}
	if n := must(s.DeleteEntries(old))(t); n != 4 { // 0 is marked as kept
		t.Fatalf("deleted %d", n)
	}
	if n := must(s.DeleteEntries(Prune{Kind: "run", KeepNewest: 1}))(t); n != 3 {
		t.Fatalf("keep newest: deleted %d", n)
	}
	if n := must(s.DeleteEntries(Prune{Kind: "run"}))(t); n != 0 {
		t.Fatal("an empty selection must not delete anything")
	}
	if n := must(s.DeleteEntries(Prune{Kind: "run", All: true, Owner: "bob"}))(t); n != 1 {
		t.Fatalf("bob: %d", n)
	}
	if l := must(s.Entries("run", "", 10))(t); len(l) != 2 || l[1].ID != "0" {
		t.Fatalf("left: %+v", l)
	}
	if err := s.Compact(); err != nil {
		t.Fatal(err)
	}
}

func TestUsers(t *testing.T) {
	s := open(t, t.TempDir(), "")
	if _, err := s.CreateUser("ann", Admin, "short"); err == nil {
		t.Fatal("short password accepted")
	}
	ann := must(s.CreateUser("ann", Admin, "correct horse"))(t)
	if _, err := s.CreateUser("ANN", Viewer, "correct horse"); err == nil {
		t.Fatal("duplicate name accepted")
	}
	if _, err := s.CheckPassword("Ann", "correct horse"); err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"ann", "wrong"}, {"zoe", "correct horse"}} {
		if _, err := s.CheckPassword(c[0], c[1]); err != ErrLogin {
			t.Fatalf("%v: %v", c, err)
		}
	}
	if _, err := s.UpdateUser(ann.ID, Editor, false, ""); err == nil {
		t.Fatal("the last administrator must stay")
	}
	if s.DeleteUser(ann.ID) == nil {
		t.Fatal("the last administrator must not be deleted")
	}
	tok := must(s.NewToken(ann.ID, "session", "", time.Hour))(t)
	api := must(s.NewToken(ann.ID, "api", "ci", 0))(t)
	if u, err := s.UserByToken(tok, "session"); err != nil || u.Name != "ann" {
		t.Fatal(u, err)
	}
	if _, err := s.UserByToken(tok, "api"); err == nil {
		t.Fatal("a session is not an API token")
	}
	must(s.UpdateUser(ann.ID, Admin, false, "another password"))(t)
	if _, err := s.UserByToken(tok, "session"); err == nil {
		t.Fatal("sessions must end when the password changes")
	}
	if _, err := s.UserByToken(api, "api"); err != nil {
		t.Fatal("API tokens stay valid when the password changes")
	}
	old := must(s.NewToken(ann.ID, "session", "", time.Nanosecond))(t)
	time.Sleep(5 * time.Millisecond)
	if _, err := s.UserByToken(old, "session"); err == nil {
		t.Fatal("expired session accepted")
	}
	if !(&User{Role: Editor}).Can(Viewer) || (&User{Role: Editor}).Can(Admin) || (*User)(nil).Can(Viewer) || (&User{Role: Admin, Disabled: true}).Can(Viewer) {
		t.Fatal("roles")
	}
}
