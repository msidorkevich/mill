package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// landedFix creates a landed goal that fixes tests; its one task landed in commit.
func landedFix(t *testing.T, s *store.Store, commit string, tests ...string) string {
	t.Helper()
	ctx := context.Background()
	names := []store.FlakyName{}
	for _, n := range tests {
		names = append(names, store.FlakyName{Kind: store.FlakyTest, Name: n})
	}
	pl := plan.Plan{Goal: "Fix it", Assumptions: []string{}, Tasks: []taskspec.Spec{
		{ID: "fix", Title: "Fix it", Kind: "test", Spec: "x", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"}}}
	_, id, err := s.ProposeFlakyFix(ctx, "seen", names, func([]store.FlakyName) (string, json.RawMessage, error) {
		raw, err := json.Marshal(pl)
		return "Fix it", raw, err
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, id, pl); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, id+"/fix", store.TaskLanded)
	if err := s.SetGoalStatus(ctx, id, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "task-landed", id, id+"/fix", map[string]string{"commit": commit, "method": "squash"}); err != nil {
		t.Fatal(err)
	}
	return id
}

// landedFixRepo is a flakyRetryRepo with the planned task g1/a (or the task file of the goal-less
// task "solo"), whose branch lacks the fix of TestX that landed as the last goal: its first gate
// pushes the fix to the remote's main, which the local main never gets. The gate fails with each
// test of the file "gate-<n>" in its n-th run. fixFile is what the fix changes.
func landedFixRepo(t *testing.T, fixFile string) (e flakyRetryRepo, fix string) {
	t.Helper()
	e = newFlakyRetryRepo(t)
	// Fix goals belong to a repository.
	s, err := store.Open(context.Background(), project.PathsAt(e.root).DB, store.Options{Repo: store.Repo{Root: e.root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	e.s = s
	commitOnMain(t, e.root, "x_test.go", "func TestX() {}\nfunc TestY() {}\n")
	bare := addRemote(t, e.root)
	fix = commitOnMain(t, e.root, fixFile, "main\n")
	gitC(t, e.root, "reset", "-q", "--hard", "HEAD~1")
	src := `d='` + e.gateDir + `'
echo x >> "$d/runs"
n=$(grep -c x "$d/runs")
[ $n = 1 ] && git push -q '` + bare + `' ` + fix + `:refs/heads/main
[ -f "$d/gate-$n" ] || exit 0
for x in $(cat "$d/gate-$n"); do echo "--- FAIL: $x (0.00s)"; done
exit 1
`
	if err := os.WriteFile(filepath.Join(e.gateDir, "gate.sh"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return e, fix
}

// landedFixGoal is landedFixRepo with the approved goal g1 and the landed fix g2; the gate's
// n-th run fails with the tests of fails[n].
func landedFixGoal(t *testing.T, fixFile string, fails map[string]string) (e flakyRetryRepo, fix string) {
	t.Helper()
	e, fix = landedFixRepo(t, fixFile)
	pl := `{"goal": "G", "assumptions": [], "tasks": [` + strings.Replace(flakyRetryTask, "ID", "a", 1) + `]}`
	if r := run(t, e.root, nil, "plan", "--file", writePlan(t, pl)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, e.root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	landedFix(t, e.s, fix, "TestX")
	e.landedFixFails(t, fails)
	return e, fix
}

func (e flakyRetryRepo) landedFixFails(t *testing.T, fails map[string]string) {
	t.Helper()
	for n, tests := range fails {
		if err := os.WriteFile(filepath.Join(e.gateDir, "gate-"+n), []byte(tests), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// landedFixWantGoals checks how many goals there are, and that task id was told once at most
// to move onto a landed fix.
func (e flakyRetryRepo) landedFixWantGoals(t *testing.T, id string, n int) {
	t.Helper()
	ctx := context.Background()
	goals, err := e.s.ListGoals(ctx)
	if err != nil || len(goals) != n {
		t.Errorf("goals = %+v, %v; want %d", goals, err, n)
	}
	evs, err := e.s.TaskEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	moves := 0
	for _, ev := range evs {
		var d store.GateFlakyBlockedData
		if ev.Kind != "gate-flaky-blocked" {
			continue
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		moves += len(d.Landed)
	}
	if moves > 1 {
		t.Errorf("%s was moved %d times", id, moves)
	}
}

// landedFixWantVerified checks that task id was moved onto fix and verified by one implementer.
func (e flakyRetryRepo) landedFixWantVerified(t *testing.T, id, fix string, r result) {
	t.Helper()
	tk := e.task(t, id)
	if r.code != ExitOK || tk.Status != store.TaskVerified {
		t.Fatalf("%s = %s (%s), want verified: %+v", id, tk.Status, tk.Reason, r)
	}
	br, err := e.s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, e.root, "merge-base", "--is-ancestor", fix, br.Name)
	if n := rebaseResolveRoles(t, e.s, id); n["implementer"] != 1 || n["verifier"] != 1 {
		t.Errorf("attempts by role = %v, want one implementer and one verifier", n)
	}
}

func TestLandedFixMovesTheTaskAndGatesItAgainInTheSameRun(t *testing.T) {
	t.Parallel()
	e, fix := landedFixGoal(t, "fix.txt", map[string]string{"1": "TestX"})
	e.script(t, flakyRetryFiles("one\n"), flakyRetryPass, "")
	r := groupBRun(t, e.root, "run", "g1")
	e.landedFixWantVerified(t, "g1/a", fix, r)
	e.landedFixWantGoals(t, "g1/a", 2)
	for _, want := range []string{"flaky test TestX is fixed on main (g2); moving onto it", flakyRetryLogLine} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
}

func TestLandedFixThatDoesNotHelpIsFollowedByANewGoal(t *testing.T) {
	t.Parallel()
	// Runs 1 and 3 are gates, 2 and 4 their re-runs.
	e, _ := landedFixGoal(t, "fix.txt", map[string]string{"1": "TestX", "3": "TestX"})
	e.script(t, flakyRetryFiles("one\n"), "", "")
	r := groupBRun(t, e.root, "run", "g1")
	tk := e.task(t, "g1/a")
	if r.code != ExitNotVerified || tk.Status != store.TaskBlocked || tk.Reason != "flaky test TestX: its fix is proposed as g3; merge it and mill retries this task when it lands" {
		t.Fatalf("g1/a = %s (%s), want blocked: %+v", tk.Status, tk.Reason, r)
	}
	e.landedFixWantGoals(t, "g1/a", 3)
}

func TestLandedFixThatConflictsBlocksTheTask(t *testing.T) {
	t.Parallel()
	e, _ := landedFixGoal(t, "a.txt", map[string]string{"1": "TestX"})
	e.script(t, flakyRetryFiles("one\n"), "", `{"error": "cannot merge them"}`)
	r := groupBRun(t, e.root, "run", "g1")
	tk := e.task(t, "g1/a")
	if r.code != ExitNotVerified || tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "moving g1/a onto main before the retry failed") {
		t.Fatalf("g1/a = %s (%s), want blocked by the move: %+v", tk.Status, tk.Reason, r)
	}
	e.landedFixWantGoals(t, "g1/a", 2)
}

func TestLandedFixOfOneOfTwoFlakyTestsBlocksOnTheOther(t *testing.T) {
	t.Parallel()
	e, _ := landedFixGoal(t, "fix.txt", map[string]string{"1": "TestX TestY"})
	e.script(t, flakyRetryFiles("one\n"), "", "")
	r := groupBRun(t, e.root, "run", "g1")
	tk := e.task(t, "g1/a")
	if r.code != ExitNotVerified || tk.Status != store.TaskBlocked || tk.Reason != "flaky test TestY: its fix is proposed as g3; merge it and mill retries this task when it lands" {
		t.Fatalf("g1/a = %s (%s), want blocked: %+v", tk.Status, tk.Reason, r)
	}
	e.landedFixWantGoals(t, "g1/a", 3)
}

func TestLandedFixOfATaskRunIsReachedByItsRetry(t *testing.T) {
	t.Parallel()
	e, fix := landedFixRepo(t, "fix.txt")
	landedFix(t, e.s, fix, "TestX")
	e.landedFixFails(t, map[string]string{"1": "TestX"})
	file := writeFile(t, strings.Replace(flakyRetryTask, "ID", "solo", 1))
	e.script(t, flakyRetryFiles("one\n"), "", "")
	r := groupBRun(t, e.root, "task", "run", "--file", file)
	if tk := e.task(t, "solo"); r.code != ExitNotVerified || tk.Reason != "flaky test TestX is fixed on main (g1); retry this task" {
		t.Fatalf("solo = %s (%s), want blocked: %+v", tk.Status, tk.Reason, r)
	}
	e.script(t, "", flakyRetryPass, "")
	e.landedFixWantVerified(t, "solo", fix, groupBRun(t, e.root, "task", "run", "--file", file, "--retry"))
	e.landedFixWantGoals(t, "solo", 1)
}
