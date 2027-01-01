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

// grantPlan is one S task.
const grantPlan = `{
  "goal": "Grant",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"}
  ]
}`

// grantScript: the first implementer attempt spends $0.90, the second $0.10; the verifier passes.
const grantScript = `{"tasks": {"g1/a": {
  "implementer": [
    {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}, "usage": [{"cost_usd": 0.9}]},
    {"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}, "usage": [{"cost_usd": 0.1}]}
  ],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]
}}}`

// grantRepo makes a repo with grantPlan approved as g1, the fake runner on grantScript and
// budget, the [budget.*] tables of the config.
func grantRepo(t *testing.T, budget string) string {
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
publish = "manual"
max_attempts = 3
worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
` + budget
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(grantScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, grantPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root
}

// grantRun runs mill as the operator alice, from origin (cli when "").
func grantRun(t *testing.T, root, origin string, args ...string) result {
	t.Helper()
	return runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		Getenv: fakeGetenv(map[string]string{"USER": "alice", store.OpOriginEnv: origin})}, args...)
}

func implementerAttempts(t *testing.T, s *store.Store, id string) int {
	t.Helper()
	as, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, a := range as {
		if a.Role == "implementer" {
			n++
		}
	}
	return n
}

func TestTaskGrantGivesABudgetBlockedTaskOneMoreAttempt(t *testing.T) {
	t.Parallel()
	// An S attempt may use $1.00; the task budget of $0.50 blocks the first one.
	root := grantRepo(t, "[budget]\nverifier_share = 1.0\n[budget.attempt]\nusd = 1.0\n[budget.task]\nusd = 0.5\n")
	ctx := context.Background()
	groupBRun(t, root, "run", "g1")
	s := openTestStore(t, root)
	tk, err := s.GetTask(ctx, "g1/a")
	if err != nil || tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "task budget cannot cover") {
		t.Fatalf("before the grant: %+v, %v", tk, err)
	}
	if n := implementerAttempts(t, s, "g1/a"); n != 0 {
		t.Fatalf("the budget let %d attempts run", n)
	}

	r := grantRun(t, root, "", "task", "grant", "g1/a")
	want := "Granted g1/a $1.00 / 200,000 tok (one more S attempt); Retrying g1/a: back to pending and ready; start (or join with) `mill run g1`.\n"
	if r.code != ExitOK || r.stdout != want {
		t.Fatalf("grant = %+v, want stdout %q", r, want)
	}
	if tk, _ := s.GetTask(ctx, "g1/a"); tk.Status != store.TaskPending {
		t.Fatalf("after the grant the task is %s, want pending", tk.Status)
	}

	// The run takes one more attempt: it spends $0.90 of $1.50, so the verifier (a whole $1.00 attempt at verifier_share 1) is blocked.
	groupBRun(t, root, "run", "g1")
	if n := implementerAttempts(t, s, "g1/a"); n != 1 {
		t.Fatalf("after the grant the run took %d attempts, want 1", n)
	}
	tk, _ = s.GetTask(ctx, "g1/a")
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "task budget cannot cover") {
		t.Fatalf("after the first run: %s: %s", tk.Status, tk.Reason)
	}

	// A second grant adds up: $2.50 covers the rest.
	if r := grantRun(t, root, store.OpOriginDashboard, "task", "grant", "g1/a"); r.code != ExitOK {
		t.Fatalf("second grant: %+v", r)
	}
	gs, err := s.TaskBudgetGrants(ctx, "g1/a")
	if err != nil || len(gs) != 2 {
		t.Fatalf("grants = %+v, %v; want 2", gs, err)
	}
	if gs[0].Limits.USD != 1 || gs[0].Origin != store.OpOriginCLI || gs[0].GrantedBy != "alice" ||
		gs[1].Limits.USD != 1 || gs[1].Origin != store.OpOriginDashboard {
		t.Errorf("grants = %+v", gs)
	}
	groupBRun(t, root, "run", "g1")
	if tk, _ := s.GetTask(ctx, "g1/a"); tk.Status != store.TaskVerified {
		t.Fatalf("after the second grant the run left the task %+v, want verified", tk)
	}
}

func TestTaskGrantRefusesWhenTheGoalBudgetBlocks(t *testing.T) {
	t.Parallel()
	root := grantRepo(t, "[budget.attempt]\nusd = 1.0\n[budget.task]\nusd = 5.0\n[budget.goal]\nusd = 0.5\n")
	ctx := context.Background()
	groupBRun(t, root, "run", "g1")
	s := openTestStore(t, root)
	before, err := s.GetTask(ctx, "g1/a")
	if err != nil || before.Status != store.TaskBlocked || !strings.Contains(before.Reason, "goal budget exhausted") {
		t.Fatalf("before the grant: %+v, %v", before, err)
	}

	r := grantRun(t, root, "", "task", "grant", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "goal budget exhausted for g1") ||
		!strings.Contains(r.stderr, "raise [budget.goal] in .mill/config.toml; a grant does not raise it; nothing was changed") {
		t.Fatalf("grant = %+v", r)
	}
	if gs, err := s.TaskBudgetGrants(ctx, "g1/a"); err != nil || len(gs) != 0 {
		t.Errorf("grants = %+v, %v; want none", gs, err)
	}
	if after, _ := s.GetTask(ctx, "g1/a"); after.Status != before.Status || after.Reason != before.Reason {
		t.Errorf("task changed: %+v", after)
	}
}

func TestTaskGrantRefusesATaskNotBlockedByItsBudget(t *testing.T) {
	t.Parallel()
	root := grantRepo(t, "[budget.attempt]\nusd = 1.0\n[budget.task]\nusd = 5.0\n")
	r := grantRun(t, root, "", "task", "grant", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "task g1/a is pending, not blocked by its budget") {
		t.Fatalf("grant of a pending task = %+v", r)
	}

	// Blocked, but by something else.
	ctx := context.Background()
	s := openTestStore(t, root)
	if err := s.SetTaskStatus(ctx, "g1/a", store.TaskBlocked, "", "the gate failed"); err != nil {
		t.Fatal(err)
	}
	r = grantRun(t, root, "", "task", "grant", "g1/a")
	if r.code != ExitError || !strings.Contains(r.stderr, "is blocked, but not by its budget (the gate failed)") ||
		!strings.Contains(r.stderr, "mill task retry g1/a") {
		t.Fatalf("grant of a gate-blocked task = %+v", r)
	}
	if gs, err := s.TaskBudgetGrants(ctx, "g1/a"); err != nil || len(gs) != 0 {
		t.Errorf("grants = %+v, %v; want none", gs, err)
	}
}

func TestTaskGrantDecidesByTheRecordedClearKind(t *testing.T) {
	t.Parallel()
	// The budgets cover an attempt, so only the recorded kind can make the grant apply.
	const budgets = "[budget.attempt]\nusd = 1.0\n[budget.task]\nusd = 5.0\n"
	for _, tc := range []struct {
		name, reason string
		clear        store.BlockClear
		code         int
	}{
		{"task budget, any reason", "worded differently", store.BlockClear{Kind: store.ClearBudget, Ref: "g1/a"}, ExitOK},
		{"goal budget", "task budget cannot cover another attempt", store.BlockClear{Kind: store.ClearBudget, Ref: "g1"}, ExitError},
		{"another cause", "task budget cannot cover another attempt", store.BlockClear{Kind: store.ClearOperator}, ExitError},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := grantRepo(t, budgets)
			s := openTestStore(t, root)
			if err := s.BlockWithClear(context.Background(), "g1/a", tc.reason, tc.clear); err != nil {
				t.Fatal(err)
			}
			r := grantRun(t, root, "", "task", "grant", "g1/a")
			if r.code != tc.code {
				t.Fatalf("grant = %+v, want exit %d", r, tc.code)
			}
			if tc.code == ExitError && !strings.Contains(r.stderr, "is blocked, but not by its budget") {
				t.Errorf("stderr = %q, want the refusal", r.stderr)
			}
		})
	}
}
