package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/testenv"
)

// flakyBlockCmd is a gate command that fails naming tests while the marker file is missing,
// which it creates.
func flakyBlockCmd(t *testing.T, tests ...string) (cmd, marker string) {
	t.Helper()
	dir := t.TempDir()
	marker = filepath.Join(dir, "marker")
	fails := "exit 1\n"
	if len(tests) > 0 {
		fails = goFails(tests...)
	}
	script := filepath.Join(dir, "gate.sh")
	testenv.WriteExecutable(t, script, []byte("[ -f '"+marker+"' ] && exit 0\ntouch '"+marker+"'\n"+fails))
	return "sh '" + script + "'", marker
}

// flakyBlockBase commits a file naming tests on main, so that no task adds them.
func flakyBlockBase(t *testing.T, e *env, tests ...string) {
	t.Helper()
	body := "package x\n"
	for _, n := range tests {
		body += "func " + n + "(t *testing.T) {}\n"
	}
	if err := os.WriteFile(filepath.Join(e.root, "x_test.go"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(context.Background(), e.root, "add tests"); err != nil {
		t.Fatal(err)
	}
}

// flakyBlockScript has agents for n attempts; every verifier passes.
func flakyBlockScript(n int) runner.Script {
	s := runner.Script{}
	for i := 0; i < n; i++ {
		s[runner.RoleImplementer] = append(s[runner.RoleImplementer], impl(map[string]string{"hello.txt": strings.Repeat("hello\n", i+1)}))
		s[runner.RoleVerifier] = append(s[runner.RoleVerifier], verdict("pass"))
	}
	return s
}

func flakyBlockGoals(t *testing.T, e *env) []store.Goal {
	t.Helper()
	goals, err := e.p.Store.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return goals
}

// flakyBlockWant checks that out is a block in phase gate with exactly reason.
func flakyBlockWant(t *testing.T, e *env, id string, out Outcome, reason string) {
	t.Helper()
	if out.Status != store.TaskBlocked || out.Reason != reason {
		t.Fatalf("outcome = %+v, want blocked: %s\n%s", out, reason, e.out)
	}
	task, err := e.p.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != store.TaskBlocked || task.Phase != store.PhaseGate || task.Reason != reason {
		t.Errorf("task = %s in %s: %s", task.Status, task.Phase, task.Reason)
	}
}

// flakyBlockGoal creates the goal that fixes test and approves it; it returns the id of the
// goal's task.
func flakyBlockGoal(t *testing.T, e *env, test string) string {
	t.Helper()
	ctx := context.Background()
	e.task(t, "seen")
	p, err := flakyfix.Propose(ctx, e.p.Store, e.p.Cfg, flakyfix.Seen{TaskID: "seen", Where: "attempt 1",
		Runs: []gate.FlakyRun{{Cmd: e.p.Cfg.CheckCmd, Tests: []string{test}, Tail: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.p.Store.GetGoal(ctx, p.New)
	if err != nil {
		t.Fatal(err)
	}
	pl, err := plan.Parse(g.Plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.p.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	return g.ID + "/" + flakyfix.TaskID
}

func TestFlakyGateBlocksTheTaskAndProposesAFix(t *testing.T) {
	t.Parallel()
	cmd, _ := flakyBlockCmd(t, "TestX/sub")
	e := setup(t, cmd, flakyBlockScript(2), nil)
	e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	flakyBlockBase(t, e, "TestX")
	e.task(t, "one")
	out := e.run(t, "one")
	goals := flakyBlockGoals(t, e)
	if len(goals) != 1 || goals[0].Status != store.GoalDraft || !strings.Contains(goals[0].Title, "TestX") {
		t.Fatalf("goals = %+v, want one draft naming TestX\n%s", goals, e.out)
	}
	flakyBlockWant(t, e, "one", out, "flaky test TestX: its fix is proposed as "+goals[0].ID+"; merge it and mill retries this task when it lands")
	if i, v := len(prompts(e.fake, runner.RoleImplementer)), len(prompts(e.fake, runner.RoleVerifier)); i != 1 || v != 0 {
		t.Errorf("implementer ran %d time(s), verifier %d; want 1 and 0", i, v)
	}
	if f := e.events(t, "one", "attempt-findings"); len(f) != 0 {
		t.Errorf("findings = %v, want none", f)
	}
	if n := e.gateResultRows(t); n != 0 {
		t.Errorf("%d gate_results rows, want 0", n)
	}
	br, err := e.p.Store.GetBranch(context.Background(), "one")
	if err != nil || br.GateSHA != "" {
		t.Errorf("gate_sha = %q, %v; want none", br.GateSHA, err)
	}
	want := map[string]any{"attempt": float64(1), "commands": []any{cmd},
		"tests": map[string]any{cmd: []any{"TestX/sub"}}, "goals": []any{goals[0].ID}}
	if evs := e.events(t, "one", "gate-flaky-blocked"); len(evs) != 1 || !reflect.DeepEqual(evs[0], want) {
		t.Errorf("gate-flaky-blocked events = %v, want %v", evs, want)
	}
}

func TestFlakyGateBlocksASecondTaskOnTheSameGoalUntilItIsDiscarded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	cmd, marker := flakyBlockCmd(t, "TestX")
	e := setup(t, cmd, flakyBlockScript(3), nil)
	e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	flakyBlockBase(t, e, "TestX")
	var ids []string
	for i, id := range []string{"one", "two", "three"} {
		if i == 2 {
			if err := e.p.Store.DeleteDraftGoal(ctx, ids[0]); err != nil {
				t.Fatal(err)
			}
		}
		e.task(t, id)
		out := e.run(t, id)
		goals := flakyBlockGoals(t, e)
		if len(goals) != 1 {
			t.Fatalf("goals after task %s = %+v, want one", id, goals)
		}
		ids = append(ids, goals[0].ID)
		flakyBlockWant(t, e, id, out, "flaky test TestX: its fix is proposed as "+goals[0].ID+"; merge it and mill retries this task when it lands")
		if err := os.Remove(marker); err != nil {
			t.Fatal(err)
		}
	}
	if ids[0] != ids[1] || ids[2] == ids[0] {
		t.Errorf("goals = %v, want the same, then a new one", ids)
	}
}

func TestFlakyGateReasonNamesUnnamedCommandsSeveralTestsAndSeveralGoals(t *testing.T) {
	t.Parallel()
	unnamed, _ := flakyBlockCmd(t)
	e := setup(t, unnamed, flakyBlockScript(1), nil)
	e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	e.task(t, "one")
	out := e.run(t, "one")
	flakyBlockWant(t, e, "one", out, "flaky `"+strx.OneLineMax(unnamed, 160)+"`: its fix is proposed as "+flakyBlockGoals(t, e)[0].ID+"; merge it and mill retries this task when it lands")

	cmd, _ := flakyBlockCmd(t, "TestX", "TestY", "TestZ")
	e = setup(t, cmd, flakyBlockScript(1), nil)
	e.p.Cfg.AutoApproveFlakyFix = false
	flakyBlockBase(t, e, "TestX", "TestY", "TestZ")
	first := strings.TrimSuffix(flakyBlockGoal(t, e, "TestX"), "/"+flakyfix.TaskID)
	e.task(t, "many")
	out = e.run(t, "many")
	for _, g := range flakyBlockGoals(t, e) {
		if g.ID != first {
			flakyBlockWant(t, e, "many", out, "flaky test TestX and 2 more: its fix is proposed as "+first+", "+g.ID+"; merge it and mill retries this task when it lands")
		}
	}
	if n := len(flakyBlockGoals(t, e)); n != 2 {
		t.Errorf("%d goals, want 2", n)
	}
}

func TestFlakyAndReallyFailingCommandAreFindingsAndANewAttempt(t *testing.T) {
	t.Parallel()
	flaky, _ := flakyBlockCmd(t)
	e := setup(t, `[ "$(grep -c hello hello.txt)" -ge 2 ]`, flakyBlockScript(2), nil)
	e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	e.task(t, "mixed", flaky)
	if out := e.run(t, "mixed"); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want verified in the second attempt\n%s", out, e.out)
	}
	if f := e.events(t, "mixed", "attempt-findings"); len(f) != 1 || !strings.Contains(jsonString(t, f[0]), "grep -c hello") {
		t.Errorf("findings = %v, want the failing command", f)
	}
	if evs, goals := e.events(t, "mixed", "gate-flaky-blocked"), flakyBlockGoals(t, e); len(evs) != 0 || len(goals) != 0 {
		t.Errorf("events %v, goals %v; want none", evs, goals)
	}
}

func TestFlakyTestTheTaskAddedIsAFinding(t *testing.T) {
	t.Parallel()
	for name, tests := range map[string][]string{
		"alone":                  {"TestAdded/sub"},
		"beside an existing one": {"TestOld", "TestAdded"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			cmd, _ := flakyBlockCmd(t, tests...)
			e := setup(t, cmd, flakyBlockScript(2), nil)
			e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
			flakyBlockBase(t, e, "TestOld")
			e.task(t, "own")
			if out := e.run(t, "own"); out.Status != store.TaskVerified || out.Attempts != 2 {
				t.Fatalf("outcome = %+v, want verified in the second attempt\n%s", out, e.out)
			}
			f := e.events(t, "own", "attempt-findings")
			if len(f) != 1 || len(f[0]["findings"].([]any)) != 1 {
				t.Fatalf("findings = %v, want one", f)
			}
			fd := f[0]["findings"].([]any)[0].(map[string]any)
			issue := fd["issue"].(string)
			for _, want := range []string{"the test TestAdded is flaky", "this task added it", "failed and then passed on the same code", tests[len(tests)-1] + " broke"} {
				if !strings.Contains(issue, want) {
					t.Errorf("finding lacks %q:\n%s", want, issue)
				}
			}
			if fd["source"] != "gate" {
				t.Errorf("source = %v", fd["source"])
			}
			sig := e.events(t, "own", SignatureEvent)
			if len(sig) != 1 || !reflect.DeepEqual(sig[0]["tests"], []any{"TestAdded"}) {
				t.Errorf("signatures = %v, want one naming TestAdded", sig)
			}
			if goals := flakyBlockGoals(t, e); len(goals) != 0 {
				t.Errorf("goals = %v, want none", goals)
			}
		})
	}
}

func TestFlakyTestIsTheTasksOwnOnlyWhenItsNameIsNew(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	flakyBlockBase(t, e, "addsNumbers")
	head, err := gitx.RevParse(context.Background(), e.root, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, start string
		own         bool
		log         bool // the check could not decide
	}{
		{"addsNumbers(int)[1]", head, false, false},
		{"CalcTest.addsNumbers[2]", head, false, false},
		{"subtracts(int)", head, true, false},
		{"[1] 2", head, false, true},
		{"subtracts", "", false, true},
		{"subtracts", "0000000000000000000000000000000000000001", false, true},
	} {
		e.out.Reset()
		got := e.p.flakyOwnTest(context.Background(), store.Task{}, flakyGate{dir: e.root, startSHA: tc.start}, tc.name)
		if got != tc.own || (e.out.Len() > 0) != tc.log {
			t.Errorf("%q at %q: own = %v, log %q; want own = %v, logged = %v", tc.name, tc.start, got, e.out, tc.own, tc.log)
		}
	}
}

func TestFixGoalTaskIsNotBlockedByAnotherFlakyTest(t *testing.T) {
	t.Parallel()
	cmd, _ := flakyBlockCmd(t, "TestOther")
	e := setup(t, cmd, flakyBlockScript(1), nil)
	e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	flakyBlockBase(t, e, "TestX", "TestOther")
	id := flakyBlockGoal(t, e, "TestX")
	if out := e.run(t, id); out.Status != store.TaskVerified || out.Attempts != 1 {
		t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
	}
	if goals := flakyBlockGoals(t, e); len(goals) != 1 {
		t.Errorf("goals = %v, want only the fix goal", goals)
	}
}

func TestFixGoalTaskFailsItsGateOnTheFlakyTestItFixes(t *testing.T) {
	t.Parallel()
	cmd, _ := flakyBlockCmd(t, "TestX/sub")
	e := setup(t, cmd, flakyBlockScript(2), nil)
	e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	flakyBlockBase(t, e, "TestX")
	id := flakyBlockGoal(t, e, "TestX")
	if out := e.run(t, id); out.Status != store.TaskVerified || out.Attempts != 2 {
		t.Fatalf("outcome = %+v, want verified in the second attempt\n%s", out, e.out)
	}
	f := e.events(t, id, "attempt-findings")
	if len(f) != 1 || !strings.Contains(jsonString(t, f[0]), "the test TestX is flaky") || !strings.Contains(jsonString(t, f[0]), "this task is to fix it") {
		t.Errorf("findings = %v", f)
	}
}

func TestFlakyGateOfAFixerRunPassesAndProposesAFix(t *testing.T) {
	t.Parallel()
	for _, origin := range []string{store.OriginKeepFix, store.OriginKeepCIFix} {
		t.Run(origin, func(t *testing.T) {
			t.Parallel()
			cmd, _ := flakyBlockCmd(t, "TestX")
			e := setup(t, cmd, flakyBlockScript(1), nil)
			e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
			flakyBlockBase(t, e, "TestX")
			e.task(t, "fixed")
			out, err := e.p.Run(WithAttemptOrigin(context.Background(), origin), "fixed")
			if err != nil || out.Status != store.TaskVerified || out.Attempts != 1 {
				t.Fatalf("outcome = %+v, %v\n%s", out, err, e.out)
			}
			if goals := flakyBlockGoals(t, e); len(goals) != 1 || !strings.Contains(goals[0].Title, "TestX") {
				t.Errorf("goals = %+v, want one naming TestX", goals)
			}
			if evs := e.events(t, "fixed", "gate-flaky-blocked"); len(evs) != 0 {
				t.Errorf("gate-flaky-blocked events = %v", evs)
			}
		})
	}
}

func TestFlakyGateBlocksEvenWhenItsFixCannotBeProposed(t *testing.T) {
	t.Parallel()
	cmd, _ := flakyBlockCmd(t, "TestX")
	e := setup(t, cmd, flakyBlockScript(1), nil)
	e.p.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	flakyBlockBase(t, e, "TestX")
	e.task(t, "one")
	if _, err := e.p.Store.DB().Exec(`DROP TABLE flaky_fixes`); err != nil {
		t.Fatal(err)
	}
	flakyBlockWant(t, e, "one", e.run(t, "one"),
		"flaky test TestX: mill could not propose its fix; plan it by hand and merge it, then retry this task")
	if !strings.Contains(e.out.String(), "no such table: flaky_fixes") {
		t.Errorf("the error is not logged:\n%s", e.out)
	}
	if evs := e.events(t, "one", "gate-flaky-blocked"); len(evs) != 1 || !reflect.DeepEqual(evs[0]["goals"], []any{}) {
		t.Errorf("gate-flaky-blocked events = %v, want one without goals", evs)
	}
}
