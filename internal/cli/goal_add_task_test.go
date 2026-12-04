package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// addTaskCLIScript is the fan-in script plus a passing script for the added task g1/d.
func addTaskCLIScript() string {
	return `{"tasks": {
  "g1/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `,
  "g1/d": ` + taskSteps(`{"d.txt": "d\n"}`) + `
}}`
}

// addTaskCLIRepo is the fan-in goal g1, approved, with a script that also covers g1/d.
func addTaskCLIRepo(t *testing.T) string {
	t.Helper()
	return goalRepo(t, addTaskCLIScript(), "")
}

// addTaskCLIFile writes a task file with id, title "Task <id>" and the given depends_on.
func addTaskCLIFile(t *testing.T, id string, deps ...string) string {
	t.Helper()
	dep := `[]`
	if len(deps) > 0 {
		dep = `["` + strings.Join(deps, `", "`) + `"]`
	}
	body := fmt.Sprintf(`{"id": %q, "title": "Task %s", "kind": "implement", "spec": "write %s.txt",
  "acceptance": ["%s.txt exists"], "checks": ["test -f %s.txt"], "owns": ["%s.txt"], "depends_on": %s}`,
		id, id, id, id, id, id, dep)
	return writeFile(t, body)
}

func addTaskCLIGoalStatus(t *testing.T, root, goal string) string {
	t.Helper()
	g, err := openStore(t, root).GetGoal(context.Background(), goal)
	if err != nil {
		t.Fatal(err)
	}
	return g.Status
}

// addTaskCLIRefused runs add-task and checks it fails with ExitError naming each of want on
// stderr, and that the task was not created.
func addTaskCLIRefused(t *testing.T, root, file string, want ...string) {
	t.Helper()
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", file)
	if r.code != ExitError {
		t.Fatalf("add-task code = %d, want %d: %+v", r.code, ExitError, r)
	}
	if r.stdout != "" {
		t.Errorf("refused add printed to stdout:\n%s", r.stdout)
	}
	for _, w := range want {
		if !strings.Contains(r.stderr, w) {
			t.Errorf("stderr missing %q:\n%s", w, r.stderr)
		}
	}
}

func TestGoalUsageListsAddTask(t *testing.T) {
	t.Parallel()
	r := run(t, t.TempDir(), nil, "goal", "--help")
	if r.code != ExitOK || !strings.Contains(r.stdout, "mill goal add-task <goal> --file <task.json>  add a task to an approved goal") {
		t.Fatalf("goal --help: %+v", r)
	}
}

func TestGoalAddTaskToApprovedGoalPrintsTaskDepsAndNext(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", "c", "a"))
	if r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	for _, want := range []string{"added task g1/d: Task d\n", "depends on: g1/c, g1/a\n", "\nNext: `mill run g1`.\n"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output missing %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "approved again") {
		t.Errorf("approved goal reported as reopened:\n%s", r.stdout)
	}
	if st := addTaskCLIGoalStatus(t, root, "g1"); st != store.GoalApproved {
		t.Errorf("goal status = %s, want approved", st)
	}
	g := run(t, root, nil, "goal", "graph", "g1")
	if g.code != ExitOK || !strings.Contains(g.stdout, "d  pending  ← a, c") || !strings.Contains(g.stdout, "4 tasks") {
		t.Errorf("goal graph does not show d:\n%+v", g)
	}
	p := run(t, root, nil, "plan", "show", "g1")
	if p.code != ExitOK || !strings.Contains(p.stdout, "Task d") {
		t.Errorf("plan show does not list d:\n%+v", p)
	}
}

func TestGoalAddTaskWithoutDependenciesSaysNone(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d"))
	if r.code != ExitOK || !strings.Contains(r.stdout, "depends on: none\n") {
		t.Fatalf("add-task: %+v", r)
	}
}

func TestGoalAddTaskPrintsWarnings(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	// d owns a.txt like a and does not depend on it: an owns-overlap warning.
	body := `{"id": "d", "title": "Task d", "kind": "implement", "spec": "s", "acceptance": ["x"],
  "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": []}`
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", writeFile(t, body))
	if r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	if !strings.Contains(r.stdout, "\nwarning: ") || !strings.Contains(r.stdout, `"d"`) {
		t.Errorf("no warning about d:\n%s", r.stdout)
	}
}

func TestGoalAddTaskReopensDoneGoalAndRunVerifiesIt(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK || !strings.Contains(r.stdout, "goal g1: done") {
		t.Fatalf("first run: %+v", r)
	}
	if st := addTaskCLIGoalStatus(t, root, "g1"); st != store.GoalDone {
		t.Fatalf("goal status after first run = %s, want done", st)
	}
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", "c"))
	if r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	for _, want := range []string{"added task g1/d: Task d\n", "depends on: g1/c\n", "goal g1 was done and is approved again\n", "Next: `mill run g1`."} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output missing %q:\n%s", want, r.stdout)
		}
	}
	if st := addTaskCLIGoalStatus(t, root, "g1"); st != store.GoalApproved {
		t.Fatalf("goal status after add = %s, want approved", st)
	}
	rr := groupBRun(t, root, "run", "g1")
	if rr.code != ExitOK || !strings.Contains(rr.stdout, "g1/d: verified") {
		t.Fatalf("second run: %+v", rr)
	}
	d, err := openStore(t, root).GetTask(context.Background(), "g1/d")
	if err != nil || d.Status != store.TaskVerified {
		t.Fatalf("g1/d = %+v, %v; want verified", d, err)
	}
}

func TestGoalAddTaskRefusesDraftGoal(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, fanInPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	addTaskCLIRefused(t, root, addTaskCLIFile(t, "d"), "goal g1 is a draft", "mill plan edit g1")
}

func TestGoalAddTaskRefusesLandedGoal(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	if err := openStore(t, root).SetGoalStatus(context.Background(), "g1", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	addTaskCLIRefused(t, root, addTaskCLIFile(t, "d"), "goal g1 has landed")
}

func TestGoalAddTaskRefusesUnknownDependency(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	addTaskCLIRefused(t, root, addTaskCLIFile(t, "d", "zz"), `cannot add task "d" to goal g1`, `depends_on "zz" is not a task in the plan`)
}

func TestGoalAddTaskRefusesDroppedDependency(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	setStatus(t, root, "g1/c", store.TaskDropped)
	addTaskCLIRefused(t, root, addTaskCLIFile(t, "d", "c"), `depends_on "c", which is dropped`)
}

func TestGoalAddTaskRefusesDuplicateID(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	addTaskCLIRefused(t, root, addTaskCLIFile(t, "a"), `cannot add task "a" to goal g1`, "ids must be unique")
}

func TestGoalAddTaskRefusesSelfDependency(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	addTaskCLIRefused(t, root, addTaskCLIFile(t, "d", "d"), `cannot add task "d" to goal g1`, "depends_on lists the task itself")
}

func TestGoalAddTaskRejectsBadFile(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	addTaskCLIRefused(t, root, writeFile(t, `{"id": "d", "title": "T", "kind": "implement", "spec": "s", "bogus": 1}`), "unknown field", "bogus")
	addTaskCLIRefused(t, root, writeFile(t, `{"id": "D!", "title": "", "kind": "implement", "spec": "s"}`), "invalid task file", "lowercase slug", "title must not be empty")
	addTaskCLIRefused(t, root, root+"/missing.json", "read task file")
}

func TestGoalAddTaskUsageErrors(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	for _, args := range [][]string{
		{"goal", "add-task"},
		{"goal", "add-task", "--file", addTaskCLIFile(t, "d")},
		{"goal", "add-task", "g1"},
	} {
		if r := run(t, root, nil, args...); r.code != ExitUsage || !strings.Contains(r.stderr, "Usage: mill goal add-task <goal> --file <task.json>") {
			t.Errorf("%v: %+v, want usage exit %d", args, r, ExitUsage)
		}
	}
}

func TestGoalAddTaskNextNamesSchedulerHoldingLock(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	paths := project.PathsAt(root)
	pid := os.Getpid()

	lock, err := runlock.AcquireScoped(paths.RunLock, runlock.Scope{Goal: "g9"})
	if err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d"))
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	want := fmt.Sprintf("Next: `mill run g1` after that scheduler ends: the running scheduler (pid %d) runs goal g9 only.", pid)
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("other-goal holder: %+v\nwant %q", r, want)
	}

	for _, sc := range []runlock.Scope{{Goal: "g1"}, {}} {
		lock, err := runlock.AcquireScoped(paths.RunLock, sc)
		if err != nil {
			t.Fatal(err)
		}
		id := "e" + sc.Goal
		r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, id))
		if err := lock.Release(); err != nil {
			t.Fatal(err)
		}
		want := fmt.Sprintf("Next: the running scheduler (pid %d) picks the task up; follow it with `mill watch`.", pid)
		if r.code != ExitOK || !strings.Contains(r.stdout, want) {
			t.Errorf("holder %+v: %+v\nwant %q", sc, r, want)
		}
	}

	lock, err = runlock.AcquireScoped(paths.RunLock, runlock.Scope{Task: "solo"})
	if err != nil {
		t.Fatal(err)
	}
	r = run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "f"))
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	want = fmt.Sprintf("Next: `mill run g1` after that scheduler ends: the running scheduler (pid %d) runs task solo only.", pid)
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("task holder: %+v\nwant %q", r, want)
	}
}
