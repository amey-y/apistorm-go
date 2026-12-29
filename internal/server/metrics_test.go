package server

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"apistorm/internal/ojson"
	"apistorm/internal/suite"
)

func TestMetricsToken(t *testing.T) {
	file := filepath.Join(t.TempDir(), "shared", "token")
	c := start(t, Config{CBPort: freePort(t), User: "root", Password: "a-long-password", MetricsToken: file})
	b, err := os.ReadFile(file)
	if err != nil || len(b) < 16 {
		t.Fatal(string(b), err)
	}
	other, err := scraperToken(file) // a second instance
	if err != nil || other != string(b) {
		t.Fatal(other, err)
	}
	if l, _ := os.ReadDir(filepath.Dir(file)); len(l) != 1 {
		t.Error("temporary files were left behind")
	}
	c.s.tested.add(&suite.Result{Name: `Smoke "1"`, Status: "failed", Targets: []*suite.TargetInfo{{Name: "QA", Passed: 3, Failed: 1}, {Name: "Dev", Passed: 4}}})
	c.s.tested.add(&suite.Result{Name: `Smoke "1"`, Status: "passed", Targets: []*suite.TargetInfo{{Name: "QA", Passed: 4}}})
	for _, x := range []struct {
		auth string
		want int
	}{{"", 401}, {"Bearer wrong", 401}, {"Bearer " + string(b), 200}, {basic("root", "a-long-password"), 200}} {
		res, body := c.with("Authorization", x.auth).raw("GET", "/metrics", "")
		if c.eq("status with "+x.auth, res.StatusCode, x.want); x.want != 200 {
			continue
		}
		for _, want := range []string{`apistorm_info{version="2.0.0",name=""} 1`, `apistorm_test_requests_total{test="Smoke \"1\"",target="QA",result="passed"} 7`, `apistorm_test_last_failed{test="Smoke \"1\"",target="QA"} 0`, `apistorm_test_last_passed{test="Smoke \"1\"",target="Dev"} 4`} {
			if !strings.Contains(body, want+"\n") {
				t.Errorf("no %s in\n%s", want, body)
			}
		}
	}
	// the token opens nothing else
	res, _ := c.with("Authorization", "Bearer "+string(b)).raw("GET", "/api/workspace", "")
	c.eq("workspace", res.StatusCode, 401)
	if err := os.WriteFile(file, []byte("short"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := scraperToken(file); err == nil {
		t.Error("a short token was accepted")
	}
}

func TestTestStatsLimit(t *testing.T) {
	var s testStats
	for i := range maxTestStats + 20 {
		s.add(&suite.Result{Name: ojson.String(i), Status: "passed", Targets: []*suite.TargetInfo{{Name: "x"}}})
		if i < 25 {
			time.Sleep(time.Millisecond)
		}
	}
	if len(s.m) != maxTestStats || s.m[testKey{"0", "x"}] != nil {
		t.Error(len(s.m))
	}
}
