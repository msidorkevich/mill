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

// addTaskCLIScript is the fan-in script plus steps for the added task g1/d.
func addTaskCLIScript() string {
	return `{"tasks": {
  "g1/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `,
  "g1/d": ` + taskSteps(`{"d.txt": "d\n"}`) + `
}}`
}

// addTaskCLIFile writes a task file for task id with the given depends_on and owns lists.
func addTaskCLIFile(t *testing.T, id, deps, owns string) string {
	t.Helper()
	return writeFile(t, fmt.Sprintf(`{"id": %q, "title": "Task %s", "kind": "implement", "spec": "write %s.txt",
  "acceptance": ["%s.txt exists"], "checks": ["test -f %s.txt"], "owns": %s, "depends_on": %s}`,
		id, id, id, id, id, owns, deps))
}

// addTaskCLIRepo is goalRepo with the fan-in plan approved as g1 and steps for g1/d.
func addTaskCLIRepo(t *testing.T) string {
	t.Helper()
	return goalRepo(t, addTaskCLIScript(), "")
}

func addTaskCLIGoalStatus(t *testing.T, root, id string) string {
	t.Helper()
	g, err := openTestStore(t, root).GetGoal(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return g.Status
}

func TestGoalUsageListsAddTask(t *testing.T) {
	t.Parallel()
	r := run(t, t.TempDir(), nil, "goal", "--help")
	if r.code != ExitOK || !strings.Contains(r.stdout, "mill goal add-task <goal> --file <task.json>  add a task to an approved goal") {
		t.Fatalf("goal --help: %+v", r)
	}
}

func TestGoalAddTaskToApprovedGoalPrintsTaskDepsWarningsAndNext(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	// d owns a.txt like pending task a, so the owns-overlap warning is printed.
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `["b"]`, `["d.txt", "a.txt"]`))
	if r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	for _, want := range []string{
		"added task g1/d: Task d\n",
		"depends on: g1/b\n",
		`warning: tasks "a" and "d" own overlapping paths`,
		"Next: `mill run g1`\n",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "back to approved") {
		t.Errorf("an approved goal did not move:\n%s", r.stdout)
	}
	tk, err := openTestStore(t, root).GetTask(context.Background(), "g1/d")
	if err != nil || tk.Status != store.TaskPending {
		t.Fatalf("g1/d = %+v, %v", tk, err)
	}
	if g := run(t, root, nil, "goal", "graph", "g1"); g.code != ExitOK || !strings.Contains(g.stdout, "○ d  pending") {
		t.Errorf("goal graph lacks d: %+v", g)
	}
	p, err := openTestStore(t, root).GoalGraph(context.Background(), "g1")
	if err != nil {
		t.Fatal(err)
	}
	if last := p.Tasks[len(p.Tasks)-1]; last.ID != "d" || last.Title != "Task d" {
		t.Errorf("task graph lacks d: %+v", p.Tasks)
	}
}

func TestGoalAddTaskWithoutDependenciesSaysNone(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `[]`, `["d.txt"]`))
	if r.code != ExitOK || !strings.Contains(r.stdout, "depends on: none\n") || strings.Contains(r.stdout, "warning:") {
		t.Fatalf("add-task: %+v", r)
	}
}

func TestGoalAddTaskToDoneGoalReopensItAndRunVerifiesTheTask(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("first run: %+v", r)
	}
	if st := addTaskCLIGoalStatus(t, root, "g1"); st != store.GoalDone {
		t.Fatalf("goal after first run = %s, want done", st)
	}
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `["c"]`, `["d.txt"]`))
	if r.code != ExitOK || !strings.Contains(r.stdout, "goal g1 moved from done back to approved") ||
		!strings.Contains(r.stdout, "depends on: g1/c\n") || !strings.Contains(r.stdout, "Next: `mill run g1`") {
		t.Fatalf("add-task: %+v", r)
	}
	if st := addTaskCLIGoalStatus(t, root, "g1"); st != store.GoalApproved {
		t.Fatalf("goal after add = %s, want approved", st)
	}
	r = groupBRun(t, root, "run", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g1/d: verified") {
		t.Fatalf("second run: %+v", r)
	}
	tk, err := openTestStore(t, root).GetTask(context.Background(), "g1/d")
	if err != nil || tk.Status != store.TaskVerified {
		t.Errorf("g1/d = %+v, %v", tk, err)
	}
	if st := addTaskCLIGoalStatus(t, root, "g1"); st != store.GoalDone {
		t.Errorf("goal after second run = %s, want done", st)
	}
}

func TestGoalAddTaskRefusals(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	// g2 stays a draft.
	if r := run(t, root, nil, "plan", "--file", writePlan(t, fanInPlan)); r.code != ExitOK {
		t.Fatalf("plan g2: %+v", r)
	}
	// g3 is approved, then marked landed.
	if r := run(t, root, nil, "plan", "--file", writePlan(t, fanInPlan)); r.code != ExitOK {
		t.Fatalf("plan g3: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g3"); r.code != ExitOK {
		t.Fatalf("approve g3: %+v", r)
	}
	if err := openTestStore(t, root).SetGoalStatus(context.Background(), "g3", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "task", "drop", "g1/c", "-m", "not needed"); r.code != ExitOK {
		t.Fatalf("drop g1/c: %+v", r)
	}
	for _, c := range []struct {
		name, goal, id, deps, want string
	}{
		{"draft", "g2", "d", `[]`, "goal g2 is a draft: edit the draft with `mill plan edit g2`"},
		{"landed", "g3", "d", `[]`, "goal g3 has landed: plan a new goal for more work"},
		{"unknown dependency", "g1", "d", `["zz"]`, `depends_on "zz" is not a task in the plan`},
		{"dropped dependency", "g1", "d", `["c"]`, `depends_on "c", which is dropped and will never run`},
		{"duplicate id", "g1", "a", `[]`, `ids must be unique`},
		{"cycle", "g1", "d", `["d"]`, `dependency cycle: d -> d`},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := run(t, root, nil, "goal", "add-task", c.goal, "--file", addTaskCLIFile(t, c.id, c.deps, `["`+c.id+`.txt"]`))
			if r.code != ExitError || !strings.Contains(r.stderr, "mill goal add-task: ") || !strings.Contains(r.stderr, c.want) || r.stdout != "" {
				t.Fatalf("add-task: %+v, want stderr containing %q", r, c.want)
			}
		})
	}
	// Nothing was added by the refusals.
	if _, err := openTestStore(t, root).GetTask(context.Background(), "g1/d"); err == nil {
		t.Errorf("g1/d exists after refused adds")
	}
}

func TestGoalAddTaskBadFileAndUsage(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	bad := writeFile(t, `{"id": "d", "title": "D", "kind": "implement", "spec": "s", "acceptance": ["x"], "colour": "red"}`)
	if r := run(t, root, nil, "goal", "add-task", "g1", "--file", bad); r.code != ExitError || !strings.Contains(r.stderr, "is not a valid task") || !strings.Contains(r.stderr, "colour") {
		t.Errorf("unknown field: %+v", r)
	}
	invalid := writeFile(t, `{"id": "D!", "title": "", "kind": "implement", "spec": "s", "acceptance": ["x"]}`)
	if r := run(t, root, nil, "goal", "add-task", "g1", "--file", invalid); r.code != ExitError || !strings.Contains(r.stderr, "title must not be empty") {
		t.Errorf("invalid fields: %+v", r)
	}
	if r := run(t, root, nil, "goal", "add-task", "g1"); r.code != ExitUsage || !strings.Contains(r.stderr, "--file is required") {
		t.Errorf("missing --file: %+v", r)
	}
	if r := run(t, root, nil, "goal", "add-task", "--file", addTaskCLIFile(t, "d", `[]`, `["d.txt"]`)); r.code != ExitUsage || !strings.Contains(r.stderr, "Usage: mill goal add-task") {
		t.Errorf("missing goal: %+v", r)
	}
}

func TestGoalAddTaskNextLineFollowsTheRunLockHolder(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		scope runlock.Scope
		want  string
	}{
		{"other goal", runlock.Scope{Goal: "g9"}, fmt.Sprintf("Next: `mill run g1` after that scheduler ends (pid %d, running goal g9 only)", os.Getpid())},
		{"same goal", runlock.Scope{Goal: "g1"}, fmt.Sprintf("Next: the running scheduler (pid %d) picks the task up; follow it with `mill watch`", os.Getpid())},
		{"every goal", runlock.Scope{}, fmt.Sprintf("Next: the running scheduler (pid %d) picks the task up; follow it with `mill watch`", os.Getpid())},
		{"task", runlock.Scope{Task: "solo"}, fmt.Sprintf("Next: `mill run g1` after that scheduler ends (pid %d, running task solo only)", os.Getpid())},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := addTaskCLIRepo(t)
			lock, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, c.scope)
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				if err := lock.Release(); err != nil {
					t.Error(err)
				}
			}()
			r := run(t, root, nil, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `[]`, `["d.txt"]`))
			if r.code != ExitOK || !strings.Contains(r.stdout, c.want+"\n") {
				t.Fatalf("add-task: %+v, want %q", r, c.want)
			}
		})
	}
}
