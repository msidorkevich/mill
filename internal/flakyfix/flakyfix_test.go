package flakyfix

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// flakyGoalStore opens the database at path for the repository root, with a task.
func flakyGoalStore(t *testing.T, path, root, task string) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, path, store.Options{Now: func() time.Time { return time.Unix(0, 0) }, Repo: store.Repo{Root: root}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	if err := s.CreateTask(ctx, taskspec.Spec{ID: task, Title: task, Kind: "docs", Spec: "x", Size: "S"}); err != nil {
		t.Fatal(err)
	}
	return s
}

func flakyGoalNewStore(t *testing.T) *store.Store {
	t.Helper()
	return flakyGoalStore(t, filepath.Join(t.TempDir(), "mill.db"), "/work/a", "t1")
}

func flakyGoalConfig(rule *config.RerunRule) config.Config {
	cfg := config.Default()
	cfg.CheckCmd = "make check"
	cfg.Rerun = rule
	cfg.AutoApproveFlakyFix = false // these tests read the draft; autoapprove_test.go covers approval
	return cfg
}

// flakyGoalRule narrows every command whose failed tests' packages are known.
var flakyGoalRule = &config.RerunRule{Cmd: "go test -run {tests} {args}"}

// flakyGoalRun is the failed run of `make check` in which tests failed.
func flakyGoalRun(tests ...string) gate.FlakyRun {
	r := gate.FlakyRun{Cmd: "make check", Tests: tests, LogPath: "/runs/t1/gate-1.log", Tail: "boom"}
	for _, n := range tests {
		r.Failed = append(r.Failed, gate.TestCase{Name: n, Package: "example.com/a", File: "go.json"})
	}
	return r
}

// flakyGoalPropose records runs in a gate-flaky event of task t1 and proposes their fix.
func flakyGoalPropose(t *testing.T, s *store.Store, cfg config.Config, runs ...gate.FlakyRun) Proposal {
	t.Helper()
	ctx := context.Background()
	d := store.GateFlakyData{Attempt: 2, Tests: map[string][]string{}}
	for _, r := range runs {
		d.Commands = append(d.Commands, r.Cmd)
		if len(r.Tests) > 0 {
			d.Tests[r.Cmd] = r.Tests
		}
	}
	seq, err := s.AppendEvent(ctx, "gate-flaky", "", "t1", d)
	if err != nil {
		t.Fatal(err)
	}
	p, err := Propose(ctx, s, cfg, Seen{TaskID: "t1", Where: "attempt 2", EventSeq: seq, Runs: runs})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// flakyGoalTask returns the one task of goal id's stored plan, which must be valid, and
// approves the goal.
func flakyGoalTask(t *testing.T, s *store.Store, id string) taskspec.Spec {
	t.Helper()
	ctx := context.Background()
	g, err := s.GetGoal(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalDraft {
		t.Fatalf("goal %s is %s, want draft", id, g.Status)
	}
	p, err := plan.Parse(g.Plan)
	if err != nil {
		t.Fatal(err)
	}
	if err := p.Validate(plan.Options{}); err != nil {
		t.Fatalf("the plan of %s is not valid: %v", id, err)
	}
	if len(p.Tasks) != 1 || p.Goal != g.Title || p.Tasks[0].Model != "" {
		t.Fatalf("plan = %+v, want one task without a model under the goal's title %q", p, g.Title)
	}
	if err := s.ApproveGoal(ctx, id, p); err != nil {
		t.Fatalf("approve %s: %v", id, err)
	}
	return p.Tasks[0]
}

func TestProposeWithRerunRuleChecksTheNarrowedCommand(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	p := flakyGoalPropose(t, s, flakyGoalConfig(flakyGoalRule), flakyGoalRun("TestA/x", "TestB"))
	if p.Title != "Fix the flaky test TestA and 1 more" || !reflect.DeepEqual(p.Goals, []string{p.New}) {
		t.Fatalf("proposal = %+v", p)
	}
	task := flakyGoalTask(t, s, p.New)
	if want := []string{"go test -run '^(TestA|TestB)$' example.com/a"}; task.Kind != "implement" || !reflect.DeepEqual(task.Checks, want) {
		t.Errorf("kind %s, checks %q; want implement with %q", task.Kind, task.Checks, want)
	}
	for _, want := range []string{"the test TestA.", "the test TestB.", "TestA/x", "task t1, attempt 2", "/runs/t1/gate-1.log", "    boom\n",
		"Find the cause", "fixed in the code", "Do not skip the test"} {
		if !strings.Contains(task.Spec, want) {
			t.Errorf("spec lacks %q:\n%s", want, task.Spec)
		}
	}
}

func TestProposeWithoutUsableRerunRuleIsATestTaskWithoutChecks(t *testing.T) {
	t.Parallel()
	for name, rule := range map[string]*config.RerunRule{
		"no rule":              nil,
		"narrows to check_cmd": {Cmd: "make check"},
	} {
		t.Run(name, func(t *testing.T) {
			s := flakyGoalNewStore(t)
			p := flakyGoalPropose(t, s, flakyGoalConfig(rule), flakyGoalRun("TestA"))
			if task := flakyGoalTask(t, s, p.New); task.Kind != "test" || len(task.Checks) != 0 {
				t.Errorf("kind %s, checks %q; want test without checks", task.Kind, task.Checks)
			}
		})
	}
}

func TestProposeCheckNeverLeavesOutAFlakyTest(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	r := flakyGoalRun("TestA")
	r.Tests = append(r.Tests, "TestLater") // failed in a later run: its package is not known
	rule := &config.RerunRule{Cmd: "go test -run {tests} {args}", Match: `^make (?P<args>.*)$`}
	p := flakyGoalPropose(t, s, flakyGoalConfig(rule), r)
	task := flakyGoalTask(t, s, p.New)
	if want := []string{"go test -run '^(TestA|TestLater)$' check"}; !reflect.DeepEqual(task.Checks, want) {
		t.Errorf("checks = %q, want %q", task.Checks, want)
	}
}

func TestProposeCreatesNoSecondGoalForACoveredTest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	first := flakyGoalPropose(t, s, cfg, flakyGoalRun("TestA/x"))
	again := flakyGoalPropose(t, s, cfg, flakyGoalRun("TestA/y"))
	if again.New != "" || !reflect.DeepEqual(again.Goals, first.Goals) {
		t.Fatalf("second proposal = %+v, want only the first goal %v", again, first.Goals)
	}
	mixed := flakyGoalPropose(t, s, cfg, flakyGoalRun("TestA", "TestB"))
	if mixed.New == "" || !reflect.DeepEqual(mixed.Goals, []string{first.New, mixed.New}) {
		t.Fatalf("mixed proposal = %+v, want %s and a new goal", mixed, first.New)
	}
	task := flakyGoalTask(t, s, mixed.New)
	if want := []string{"go test -run '^(TestB)$' example.com/a"}; task.Title != "Fix the flaky test TestB" || !reflect.DeepEqual(task.Checks, want) {
		t.Errorf("title %q, checks %q; want only TestB", task.Title, task.Checks)
	}
	if goals, err := s.ListGoals(ctx); err != nil || len(goals) != 2 {
		t.Errorf("goals = %d, %v, want 2", len(goals), err)
	}
}

func TestProposeUnnamedFlakyCommandGetsOneGoal(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	cfg := flakyGoalConfig(flakyGoalRule)
	first := flakyGoalPropose(t, s, cfg, flakyGoalRun())
	if first.Title != "Fix the flaky command `make check`" {
		t.Fatalf("title = %q", first.Title)
	}
	if again := flakyGoalPropose(t, s, cfg, flakyGoalRun()); again.New != "" || !reflect.DeepEqual(again.Goals, first.Goals) {
		t.Fatalf("second proposal = %+v, want the goal %s", again, first.New)
	}
	// A package failure is no test name either.
	pkg := flakyGoalRun()
	pkg.Tests = []string{"pkg:example.com/a"}
	if p := flakyGoalPropose(t, s, cfg, pkg); p.New != "" {
		t.Fatalf("proposal for a package failure = %+v, want the goal %s", p, first.New)
	}
	if task := flakyGoalTask(t, s, first.New); task.Kind != "test" || !strings.Contains(task.Spec, "`make check`") {
		t.Errorf("task = %+v", task)
	}
}

func TestProposeSpecCountsEarlierFlakyGatesOfThisRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	s := flakyGoalStore(t, path, "/work/a", "t1")
	flakyGoalStore(t, path, "/work/b", "t2")
	for _, id := range []string{"t1", "t1", "t2"} {
		if _, err := s.AppendEvent(ctx, "gate-flaky", "", id, store.GateFlakyData{
			Commands: []string{"make check"}, Tests: map[string][]string{"make check": {"TestA/x"}}}); err != nil {
			t.Fatal(err)
		}
	}
	p := flakyGoalPropose(t, s, flakyGoalConfig(nil), flakyGoalRun("TestA"))
	if task := flakyGoalTask(t, s, p.New); !strings.Contains(task.Spec, "flaky in 2 earlier gate(s)") {
		t.Errorf("spec does not state 2 earlier flaky gates:\n%s", task.Spec)
	}
}

func TestProposeSpecKeepsTheLastTwentyLinesOfTheFailingRun(t *testing.T) {
	t.Parallel()
	s := flakyGoalNewStore(t)
	r := flakyGoalRun("TestA")
	var lines []string
	for i := 1; i <= 30; i++ {
		lines = append(lines, fmt.Sprintf("line %d.", i))
	}
	r.Tail = strings.Join(lines, "\n")
	p := flakyGoalPropose(t, s, flakyGoalConfig(nil), r)
	spec := flakyGoalTask(t, s, p.New).Spec
	if strings.Contains(spec, "line 10.") || !strings.Contains(spec, "line 11.\n") || !strings.Contains(spec, "line 30.\n") {
		t.Errorf("spec does not hold exactly lines 11 to 30:\n%s", spec)
	}
}
