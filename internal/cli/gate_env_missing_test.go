package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// gateEnvScript gives g1/a and g1/b one implementer step and one verifier step each: a retry
// that needed another implementer attempt would run out of script.
const gateEnvScript = `{"tasks": {
  "g1/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

// gateEnvRepo makes a repo whose check_cmd is a fake command failing with `sh: gotool:
// command not found` (exit 127) until the file "fixed" exists in fixDir, counting its runs
// there, with goal g1 of two independent tasks approved.
func gateEnvRepo(t *testing.T) (root, fixDir string) {
	t.Helper()
	fixDir = t.TempDir()
	script := filepath.Join(fixDir, "gate.sh")
	src := `d='` + fixDir + `'
n=$(cat "$d/count" 2>/dev/null || echo 0); echo $((n+1)) > "$d/count"
[ -f "$d/fixed" ] && exit 0
echo "sh: gotool: command not found" >&2
exit 127
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	root = gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "sh ` + script + `"
gate_check_base = true
max_attempts = 1
max_parallel = 2
publish = "manual"
worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(gateEnvScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, independentPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root, fixDir
}

func gateEnvRuns(t *testing.T, fixDir string) int {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(fixDir, "count"))
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

func TestGateEnvMissingRetryRerunsGateAtHeadForBothTasks(t *testing.T) {
	t.Parallel()
	root, fixDir := gateEnvRepo(t)
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitNotVerified {
		t.Fatalf("run: %+v", r)
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	for _, id := range []string{"g1/a", "g1/b"} {
		tk, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "the gate environment cannot run `sh ") ||
			!strings.Contains(tk.Reason, "`gotool` is not on PATH (PATH seen by the gate: ") ||
			!strings.HasSuffix(tk.Reason, "; fix the environment, then `mill run g1 --retry-blocked`") {
			t.Fatalf("%s = %s (%q), want blocked on the gate environment", id, tk.Status, tk.Reason)
		}
	}
	if n := gateEnvRuns(t, fixDir); n != 2 {
		t.Fatalf("the gate command ran %d times, want once per task", n)
	}
	heads := map[string]string{}
	for _, id := range []string{"g1/a", "g1/b"} {
		br, err := s.GetBranch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		heads[id] = br.HeadSHA
	}

	if err := os.WriteFile(filepath.Join(fixDir, "fixed"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	r := groupBRun(t, root, "run", "g1", "--retry-blocked")
	if r.code != ExitOK {
		t.Fatalf("retry run: %+v", r)
	}
	for _, id := range []string{"g1/a", "g1/b"} {
		tk, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskVerified {
			t.Errorf("%s = %s (%q), want verified", id, tk.Status, tk.Reason)
		}
		if n := retryBaseAttempts(t, root, id); n != 1 {
			t.Errorf("%s has %d implementer attempts, want 1: the retry ran the implementer", id, n)
		}
		br, err := s.GetBranch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if br.HeadSHA != heads[id] || br.GateSHA != heads[id] {
			t.Errorf("%s head %s gate %s, want both at its blocked head %s", id, br.HeadSHA, br.GateSHA, heads[id])
		}
		evs, err := s.TaskEvents(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			if e.Kind == "gate-base-failing" || (e.Kind == "attempt-findings" && strings.Contains(string(e.Data), "gotool")) {
				t.Errorf("%s has a %s event from the environment block: %s", id, e.Kind, e.Data)
			}
		}
	}
	if n := gateEnvRuns(t, fixDir); n != 4 {
		t.Errorf("the gate command ran %d times, want 4 (once per task per run)", n)
	}
}
