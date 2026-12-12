package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// retryBaseCheckCmd fails while the base has the marker file "broken".
const retryBaseCheckCmd = "test ! -f broken"

// retryBaseScript runs g1/a once and g1/b twice (its first run and the retry).
const retryBaseScript = `{"tasks": {
  "g1/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}},
                        {"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}},
                           {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}},
                        {"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

// retryBaseRepo makes a repo on main whose check_cmd reads the marker file, with the chain
// plan (g1/a, then g1/b) approved as g1.
func retryBaseRepo(t *testing.T) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "` + retryBaseCheckCmd + `"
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
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(retryBaseScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root
}

// retryBaseAttempts counts the implementer attempts of task id: the fake implementer's calls.
func retryBaseAttempts(t *testing.T, root, id string) int {
	t.Helper()
	as, err := openTestStore(t, root).Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range as {
		if a.Role == string(runner.RoleImplementer) {
			n++
		}
	}
	return n
}

func TestRetryBaseStillRedKeepsTaskBlockedWithoutAnAttempt(t *testing.T) {
	t.Parallel()
	root := retryBaseRepo(t)
	commitOnMain(t, root, "broken", "x\n")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitNotVerified {
		t.Fatalf("run: %+v", r)
	}
	s := openTestStore(t, root)
	tk, err := s.GetTask(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "fail on the task's starting point") {
		t.Fatalf("g1/a = %s (%s), want blocked on its starting point", tk.Status, tk.Reason)
	}
	if n := retryBaseAttempts(t, root, "g1/a"); n != 1 {
		t.Fatalf("g1/a has %d attempts after the first run, want 1", n)
	}

	r := groupBRun(t, root, "run", "g1", "--retry-blocked")
	if r.code != ExitNotVerified {
		t.Fatalf("retry run: %+v", r)
	}
	tk, err = s.GetTask(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	start := strx.ShortN(gitC(t, root, "rev-parse", "main"), 10)
	want := "gate command(s) `" + retryBaseCheckCmd + "` still fail on main at " + start + "; fix it on main, then mill run g1 --retry-blocked"
	if tk.Status != store.TaskBlocked || tk.Reason != want {
		t.Errorf("g1/a = %s (%q), want blocked with %q", tk.Status, tk.Reason, want)
	}
	if n := retryBaseAttempts(t, root, "g1/a"); n != 1 {
		t.Errorf("g1/a has %d attempts after the retry, want 1: the implementer ran on a red base\n%s", n, r.stdout)
	}
	if strings.Contains(r.stdout, "g1/a: started") {
		t.Errorf("g1/a started:\n%s", r.stdout)
	}
}

func TestRetryBaseFixedRestacksUnlandedParentBeforeChildRuns(t *testing.T) {
	t.Parallel()
	root := retryBaseRepo(t)
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	// The base turns red and g1/b is blocked by its gate failing on its starting point.
	commitOnMain(t, root, "broken", "x\n")
	setStatus(t, root, "g1/b", store.TaskBlocked)
	s := openTestStore(t, root)
	if _, err := s.AppendEvent(context.Background(), scheduler.EventGateBaseFailing, "", "g1/b",
		map[string]any{"attempt": 1, "commands": []string{retryBaseCheckCmd}}); err != nil {
		t.Fatal(err)
	}
	// The base is fixed on main after the block.
	gitC(t, root, "rm", "-q", "broken")
	gitC(t, root, "commit", "-q", "-m", "main: fix")
	tip := gitC(t, root, "rev-parse", "main")

	r := groupBRun(t, root, "run", "g1", "--retry-blocked")
	if r.code != ExitOK {
		t.Fatalf("retry run: %+v", r)
	}
	if !strings.Contains(r.stdout, "g1/a: restacked onto main") || !strings.Contains(r.stdout, "g1/b: gate passes on main") {
		t.Errorf("stdout lacks the restack and gate lines:\n%s", r.stdout)
	}
	ctx := context.Background()
	a, err := s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	aHead := gitC(t, root, "rev-parse", a.Name)
	// gitC fails the test unless main's fixed tip is an ancestor of the parent's branch.
	gitC(t, root, "merge-base", "--is-ancestor", tip, aHead)
	if got, _ := statusOf(t, s, "g1/a"); got != store.TaskVerified {
		t.Errorf("g1/a = %s, want verified", got)
	}
	b, err := s.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if b.StartSHA != aHead {
		t.Errorf("g1/b starts at %s, want the restacked parent's head %s", b.StartSHA, aHead)
	}
	if got, _ := statusOf(t, s, "g1/b"); got != store.TaskVerified {
		t.Errorf("g1/b = %s, want verified\n%s", got, r.stdout)
	}
	if n := retryBaseAttempts(t, root, "g1/b"); n != 2 {
		t.Errorf("g1/b has %d attempts, want 2 (its run and the retry)", n)
	}
}
