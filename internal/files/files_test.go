package files

import (
	"context"
	"io"
	"testing"
	"time"

	"apistorm/internal/gen"
)

func manager(t *testing.T, data, out string, keep time.Duration) (*Manager, context.CancelFunc) {
	t.Helper()
	m, err := NewManager(Config{DataDir: data, OutputDir: out, MaxCount: 1e6, Retention: keep, Parallel: 1, Log: func(string) {}, Changed: func() {}})
	if err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { m.Run(ctx); close(done) }()
	end := func() { stop(); <-done }
	t.Cleanup(end)
	return m, end
}

func wait(t *testing.T, m *Manager, id string) Job {
	t.Helper()
	for range 400 {
		if j, err := m.Get(id); err == nil && j.Finished != nil {
			return j
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("the job does not end")
	return Job{}
}

func TestFilesSurviveRestart(t *testing.T) {
	data, out := t.TempDir(), t.TempDir()
	m, stop := manager(t, data, out, time.Hour)
	j, err := m.Submit(&gen.Spec{Count: 50, Formats: []string{"csv"}})
	if err != nil {
		t.Fatal(err)
	}
	wait(t, m, j.ID)
	o, err := m.Create("messages of a run", "messages")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(o, "a,b\n1,2\n"); err != nil {
		t.Fatal(err)
	}
	o.Close(1, nil)
	if _, err := m.Create("cut off", "messages"); err != nil { // never closed: the program stops
		t.Fatal(err)
	}
	stop()

	m, _ = manager(t, data, out, time.Hour)
	l := m.List()
	if len(l) != 3 {
		t.Fatalf("%d jobs", len(l))
	}
	for _, j := range l {
		if j.Status == Running || j.Status == Queued {
			t.Errorf("%s is %s although nobody works on it", j.Name, j.Status)
		}
	}
	f, err := m.Open(o.ID(), l2(t, m, o.ID()).Files[0].Name)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(f)
	f.Close()
	if string(b) != "a,b\n1,2\n" {
		t.Errorf("%q", b)
	}
	for _, name := range []string{"../x", "/etc/passwd", "", "nothing.csv"} {
		if f, err := m.Open(o.ID(), name); err == nil {
			f.Close()
			t.Error("opened", name)
		}
	}
}

func l2(t *testing.T, m *Manager, id string) Job {
	j, err := m.Get(id)
	if err != nil || len(j.Files) == 0 {
		t.Fatal(err, j)
	}
	return j
}

func TestDeleteOlder(t *testing.T) {
	m, _ := manager(t, t.TempDir(), t.TempDir(), 0)
	var ids []string
	for range 2 {
		j, err := m.Submit(&gen.Spec{Count: 5})
		if err != nil {
			t.Fatal(err)
		}
		wait(t, m, j.ID)
		ids = append(ids, j.ID)
	}
	if err := m.SetKeep(ids[0], true); err != nil {
		t.Fatal(err)
	}
	if n := m.DeleteOlder(time.Now().Add(-time.Hour), false); n != 0 {
		t.Error("deleted new files:", n)
	}
	if n := m.DeleteOlder(time.Now().Add(time.Second), true); n != 1 {
		t.Error("counted", n)
	}
	if n := m.DeleteOlder(time.Now().Add(time.Second), false); n != 1 {
		t.Error("deleted", n)
	}
	if _, err := m.Get(ids[0]); err != nil {
		t.Error("the kept one is gone")
	}
	if n, bytes, _ := m.Usage(); n != 1 || bytes == 0 {
		t.Error(n, bytes)
	}
}
