package doctor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// runsSizeRepo is an initialised repository whose .mill/runs holds 3000 bytes of logs.
func runsSizeRepo(t *testing.T) string {
	t.Helper()
	dir := gitRepo(t)
	p := initRepo(t, dir, "check_cmd = \"true\"\n")
	logDir := filepath.Join(p.Runs, "t1", "a1")
	if err := os.MkdirAll(logDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(logDir, "agent.log"), make([]byte, 3000), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestRunsSizeWarnsAboveThresholdWithGCHint(t *testing.T) {
	t.Parallel()
	dir := runsSizeRepo(t)
	o := fakeEnv{tools: map[string]string{"git": "git version 2.50.1"}}.opts(dir)
	o.RunsWarnBytes = 1024 // stands in for 1 GB so the test writes kilobytes
	r := Run(context.Background(), o)
	c := byName(r)["runs size"]
	if c.Status != Warn || !strings.Contains(c.Detail, "2.9 KB") || !strings.Contains(c.Detail, "run mill gc to remove old run logs") {
		t.Fatalf("runs size = %+v, want warn with the size 2.9 KB and the mill gc hint", c)
	}
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"name":"runs size","status":"warn"`) {
		t.Errorf("doctor JSON lacks the runs size check:\n%s", raw)
	}
}

func TestRunsSizeReportsSizeBelowThreshold(t *testing.T) {
	t.Parallel()
	dir := runsSizeRepo(t)
	o := fakeEnv{tools: map[string]string{"git": "git version 2.50.1"}}.opts(dir)
	c := byName(Run(context.Background(), o))["runs size"]
	if c.Status != OK || !strings.Contains(c.Detail, "2.9 KB") || strings.Contains(c.Detail, "mill gc") {
		t.Fatalf("runs size = %+v, want ok reporting 2.9 KB without a hint", c)
	}
}

func TestRunsSizeHumanBytes(t *testing.T) {
	t.Parallel()
	for n, want := range map[int64]string{0: "0 B", 512: "512 B", 1536: "1.5 KB", 2254857830: "2.1 GB"} {
		if got := HumanBytes(n); got != want {
			t.Errorf("HumanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
