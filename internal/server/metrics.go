package server

import (
	"crypto/subtle"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"apistorm/internal/engine"
	"apistorm/internal/store"
	"apistorm/internal/suite"
)

// scraperToken reads the token for Prometheus from a file, or creates it. Several instances may share the file.
func scraperToken(file string) (string, error) {
	if file == "" {
		return "", nil
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return "", err
	}
	token := store.NewSecret()
	// written under another name first, so that nobody reads half a token
	tmp := fmt.Sprintf("%s.%s", file, token[:8])
	// Prometheus runs as another user, so it must be able to read the file
	if err := os.WriteFile(tmp, []byte(token), 0o644); err != nil {
		return "", fmt.Errorf("the token for /metrics cannot be written: %w", err)
	}
	defer os.Remove(tmp)
	if err := os.Link(tmp, file); err != nil && !errors.Is(err, fs.ErrExist) {
		return "", fmt.Errorf("the token for /metrics cannot be written: %w", err)
	}
	b, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	if token = strings.TrimSpace(string(b)); len(token) < 16 {
		return "", fmt.Errorf("the token in %s is too short, use at least 16 characters", file)
	}
	return token, nil
}

func (s *Server) metricsRoute() {
	s.route("GET /metrics", "", func(c *call) (any, error) {
		t, _ := strings.CutPrefix(c.r.Header.Get("Authorization"), "Bearer ")
		if s.scraper == "" || subtle.ConstantTimeCompare([]byte(t), []byte(s.scraper)) != 1 {
			if u := s.userOf(c.r); u == nil || !u.Can(store.Viewer) {
				c.sent = true
				c.w.Header().Set("WWW-Authenticate", `Basic realm="ApiStorm"`)
				http.Error(c.w, "Log in, or use the token for /metrics", http.StatusUnauthorized)
				return nil, nil
			}
		}
		return s.metrics(c)
	})
}

var bootedAt = time.Now()

type (
	headFunc func(name, kind, help string)
	lineFunc func(name string, v float64, labels ...string)
)

func (s *Server) processMetrics(head headFunc, line lineFunc) {
	head("info", "gauge", "Version and name of this instance.")
	line("info", 1, "version", engine.Version, "name", s.cfg.Instance)
	head("start_time_seconds", "gauge", "When this instance was started.")
	line("start_time_seconds", float64(bootedAt.Unix()))
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	head("memory_bytes", "gauge", "Memory taken from the system.")
	line("memory_bytes", float64(m.Sys-m.HeapReleased))
	head("goroutines", "gauge", "Parallel activities inside the program.")
	line("goroutines", float64(runtime.NumGoroutine()))
}

/* ---------------------------------------------- results of tests per target */

type testKey struct{ test, target string }

type testCount struct {
	passed, failed   int64
	lastPass, lastNo int
	at               time.Time
}

type testStats struct {
	mu sync.Mutex
	m  map[testKey]*testCount
}

const maxTestStats = 500

func (t *testStats) add(r *suite.Result) {
	if r.Status == "stopped" {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.m == nil {
		t.m = map[testKey]*testCount{}
	}
	for _, x := range r.Targets {
		k := testKey{r.Name, x.Name}
		c := t.m[k]
		if c == nil {
			c = &testCount{}
			t.m[k] = c
		}
		c.passed, c.failed = c.passed+int64(x.Passed), c.failed+int64(x.Failed)
		c.lastPass, c.lastNo, c.at = x.Passed, x.Failed, time.Now()
	}
	for len(t.m) > maxTestStats {
		var oldest testKey
		for k, c := range t.m {
			if o := t.m[oldest]; o == nil || c.at.Before(o.at) {
				oldest = k
			}
		}
		delete(t.m, oldest)
	}
}

func (t *testStats) write(head headFunc, line lineFunc) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.m) == 0 {
		return
	}
	keys := slices.SortedFunc(maps.Keys(t.m), func(a, b testKey) int {
		if c := strings.Compare(a.test, b.test); c != 0 {
			return c
		}
		return strings.Compare(a.target, b.target)
	})
	each := func(name, kind, help string, fn func(c *testCount, l []string)) {
		head(name, kind, help)
		for _, k := range keys {
			fn(t.m[k], []string{"test", k.test, "target", k.target})
		}
	}
	each("test_requests_total", "counter", "Requests of finished tests by result.", func(c *testCount, l []string) {
		line("test_requests_total", float64(c.passed), append(slices.Clone(l), "result", "passed")...)
		line("test_requests_total", float64(c.failed), append(l, "result", "failed")...)
	})
	each("test_last_failed", "gauge", "Failed requests of the last run of a test.", func(c *testCount, l []string) { line("test_last_failed", float64(c.lastNo), l...) })
	each("test_last_passed", "gauge", "Passed requests of the last run of a test.", func(c *testCount, l []string) { line("test_last_passed", float64(c.lastPass), l...) })
	each("test_last_run_timestamp_seconds", "gauge", "When a test finished last.", func(c *testCount, l []string) {
		line("test_last_run_timestamp_seconds", float64(c.at.Unix()), l...)
	})
}
