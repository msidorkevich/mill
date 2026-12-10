package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// reopenPlan is goal g1: b depends on a; c depends on nothing.
const reopenPlan = `{
  "goal": "Reopen",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write b.txt", "acceptance": ["b.txt exists"],
     "checks": ["test -f a.txt && test -f b.txt"], "owns": ["b.txt"], "depends_on": ["a"], "size": "S"},
    {"id": "c", "title": "C", "kind": "implement", "spec": "write c.txt", "acceptance": ["c.txt exists"],
     "checks": ["test -f c.txt"], "owns": ["c.txt"], "depends_on": [], "size": "S"}
  ]
}`

// reopenRepo makes a repository with goal g1 of reopenPlan run to the end on the fake
// runner: every task is verified and the goal is done.
func reopenRepo(t *testing.T) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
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
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(fanInScript(`{"a.txt": "a\n"}`)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, reopenPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	return root
}

// reopenRejected makes reopenRepo and rejects g1/a, which puts g1/b on hold.
func reopenRejected(t *testing.T) string {
	t.Helper()
	root := reopenRepo(t)
	if r := run(t, root, nil, "review", "reject", "g1/a", "-m", "wrong approach"); r.code != ExitOK {
		t.Fatalf("reject: %+v", r)
	}
	return root
}

// reopenAttempts returns the number of attempts of each of ids.
func reopenAttempts(t *testing.T, s *store.Store, ids ...string) map[string]int {
	t.Helper()
	out := map[string]int{}
	for _, id := range ids {
		n, err := s.MaxAttemptN(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		out[id] = n
	}
	return out
}

func TestRetryBlockedLeavesRejectedAndHeldTasks(t *testing.T) {
	t.Parallel()
	for _, args := range [][]string{{"run", "g1", "--retry-blocked"}, {"run", "--retry-blocked"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			t.Parallel()
			root := reopenRejected(t)
			ctx := context.Background()
			s := openTestStore(t, root)
			before := reopenAttempts(t, s, "g1/a", "g1/b")
			r := groupBRun(t, root, args...)
			if strings.Contains(r.stdout, "g1/a: started") || strings.Contains(r.stdout, "g1/b: started") {
				t.Fatalf("%v started a rejected or held task: %+v", args, r)
			}
			if args[1] == "g1" && !strings.Contains(r.stdout, "`mill review reopen g1/a`") {
				t.Errorf("the blocked goal's next step does not name `mill review reopen g1/a`:\n%s", r.stdout)
			}
			if after := reopenAttempts(t, s, "g1/a", "g1/b"); after["g1/a"] != before["g1/a"] || after["g1/b"] != before["g1/b"] {
				t.Errorf("attempts = %v, want %v: an agent ran", after, before)
			}
			a, _ := s.GetTask(ctx, "g1/a")
			b, _ := s.GetTask(ctx, "g1/b")
			if a.Status != store.TaskBlocked || a.HeldBy != "g1/a" || b.Status != store.TaskBlocked || b.HeldBy != "g1/a" {
				t.Fatalf("a=%+v\nb=%+v\nwant both blocked, held by g1/a", a, b)
			}
		})
	}
}

func TestReviewReopenReleasesRejectionAndHolds(t *testing.T) {
	t.Parallel()
	root := reopenRejected(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	r := run(t, root, nil, "review", "reopen", "g1/a")
	if r.code != ExitOK {
		t.Fatalf("reopen: %+v", r)
	}
	for _, want := range []string{
		"Reopened g1/a: back to pending; its branch is kept and the next run starts a new attempt.",
		"g1/b: verified", "mill run g1"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("reopen output lacks %q:\n%s", want, r.stdout)
		}
	}
	a, _ := s.GetTask(ctx, "g1/a")
	b, _ := s.GetTask(ctx, "g1/b")
	if a.Status != store.TaskPending || a.HeldBy != "" {
		t.Errorf("a = %+v, want pending and not held", a)
	}
	if b.Status != store.TaskVerified || b.HeldBy != "" {
		t.Errorf("b = %+v, want released back to verified", b)
	}
	if !gitx.BranchExists(ctx, root, "mill/g1/a") {
		t.Error("branch mill/g1/a was removed; reopen keeps it")
	}
	// The next run starts a new attempt of g1/a only.
	before := reopenAttempts(t, s, "g1/a")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK || !strings.Contains(r.stdout, "g1/a: started") {
		t.Fatalf("run after reopen: %+v", r)
	}
	if after := reopenAttempts(t, s, "g1/a"); after["g1/a"] != before["g1/a"]+1 {
		t.Errorf("attempts of g1/a = %d, want %d", after["g1/a"], before["g1/a"]+1)
	}
}

func TestReviewReopenRefusesTaskNotRejected(t *testing.T) {
	t.Parallel()
	root := reopenRejected(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	r := run(t, root, nil, "review", "reopen", "g1/c")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/c is verified") || !strings.Contains(r.stderr, "not rejected") {
		t.Errorf("reopen of a verified task: %+v", r)
	}
	r = run(t, root, nil, "review", "reopen", "g1/b")
	if r.code != ExitError || !strings.Contains(r.stderr, "g1/b is blocked") || !strings.Contains(r.stderr, "mill review reopen g1/a") {
		t.Errorf("reopen of a held task: %+v", r)
	}
	if b, _ := s.GetTask(ctx, "g1/b"); b.Status != store.TaskBlocked || b.HeldBy != "g1/a" {
		t.Errorf("refused reopen changed g1/b: %+v", b)
	}
}

func TestReviewRejectListsSkippedRunningDescendantsAndNamesReopen(t *testing.T) {
	t.Parallel()
	root := reopenRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	// Another live process (this test binary, whose command line the claim names) runs g1/b.
	live := store.Claimer{Owner: "reopen-live-pipeline", PID: os.Getpid(), Executable: os.Args[0]}
	if err := s.ClaimTasks(ctx, live, []string{"g1/b"}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.ReleaseClaims(context.Background(), live, []string{"g1/b"}) })
	setStatus(t, root, "g1/b", store.TaskRunning)

	r := run(t, root, nil, "review", "reject", "g1/a", "-m", "wrong approach")
	if r.code != ExitOK {
		t.Fatalf("reject: %+v", r)
	}
	for _, want := range []string{"running in a live pipeline", "  g1/b\n", "mill review reopen g1/a"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("reject output lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "--retry-blocked") {
		t.Errorf("reject still suggests --retry-blocked:\n%s", r.stdout)
	}
	if b, _ := s.GetTask(ctx, "g1/b"); b.Status != store.TaskRunning || b.HeldBy != "" {
		t.Errorf("skipped task changed: %+v", b)
	}
}
