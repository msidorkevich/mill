package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// addTaskGoal creates goal g1 with tasks a and b (b depends on a), approves it and sets the
// goal to status.
func addTaskGoal(t *testing.T, s *Store, status string) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	a, b := addTaskSpec("a"), addTaskSpec("b")
	a.Owns = []string{"a.go"}
	b.Owns = []string{"b.go"}
	b.DependsOn = []string{"a"}
	p := plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{a, b}}
	if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	if status != GoalApproved {
		if _, err := s.DB().Exec(`UPDATE goals SET status = ? WHERE id = ?`, status, g.ID); err != nil {
			t.Fatal(err)
		}
	}
	return g.ID
}

func addTaskSpec(id string) taskspec.Spec {
	return taskspec.Spec{
		ID: id, Title: "Title " + id, Kind: "implement", Spec: "do it",
		Acceptance: []string{"works"}, Checks: []string{"go test -run X ./x/"}, Owns: []string{id + ".go"}, Size: "S",
	}
}

func addTaskSetStatus(t *testing.T, s *Store, id, status string) {
	t.Helper()
	if _, err := s.DB().Exec(`UPDATE tasks SET status = ? WHERE id = ?`, status, id); err != nil {
		t.Fatal(err)
	}
}

// addTaskSnapshot captures what a refused add must leave unchanged.
type addTaskSnapshot struct {
	tasks, deps, events int
	plan, status        string
}

func addTaskSnap(t *testing.T, s *Store, goalID string) addTaskSnapshot {
	t.Helper()
	var sn addTaskSnapshot
	db := s.DB()
	for _, q := range []struct {
		sql string
		dst *int
	}{{`SELECT COUNT(*) FROM tasks`, &sn.tasks}, {`SELECT COUNT(*) FROM deps`, &sn.deps}, {`SELECT COUNT(*) FROM events`, &sn.events}} {
		if err := db.QueryRow(q.sql).Scan(q.dst); err != nil {
			t.Fatal(err)
		}
	}
	if err := db.QueryRow(`SELECT plan, status FROM goals WHERE id = ?`, goalID).Scan(&sn.plan, &sn.status); err != nil {
		t.Fatal(err)
	}
	return sn
}

// addTaskRefused adds spec, expects an error containing every want and checks nothing changed.
func addTaskRefused(t *testing.T, s *Store, goalID string, spec taskspec.Spec, want ...string) error {
	t.Helper()
	before := addTaskSnap(t, s, goalID)
	_, err := s.AddGoalTask(context.Background(), goalID, spec, "make check", plan.Toolchain{})
	if err == nil {
		t.Fatal("add succeeded, want an error")
	}
	for _, w := range want {
		if !strings.Contains(err.Error(), w) {
			t.Errorf("error %q does not contain %q", err, w)
		}
	}
	if after := addTaskSnap(t, s, goalID); after != before {
		t.Errorf("refused add changed state:\nbefore %+v\nafter  %+v", before, after)
	}
	return err
}

func addTaskEventKinds(t *testing.T, s *Store, taskID string) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	var kinds []string
	for _, e := range evs {
		kinds = append(kinds, e.Kind)
	}
	return kinds
}

func addTaskGoalStatusEvents(t *testing.T, s *Store, goalID string) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM events WHERE kind = 'goal-status' AND goal_id = ?`, goalID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestAddGoalTaskToApprovedGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	c := addTaskSpec("c")
	c.DependsOn = []string{"a", "b"}
	c.Size = ""
	got, err := s.AddGoalTask(ctx, g, c, "make check", plan.Toolchain{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Task.ID != "g1/c" || got.Task.Status != TaskPending || got.Task.GoalID != g || got.Task.Size != "S" {
		t.Fatalf("task = %+v", got.Task)
	}
	if want := []string{"g1/a", "g1/b"}; !reflect.DeepEqual(got.DependsOn, want) {
		t.Fatalf("DependsOn = %v, want %v", got.DependsOn, want)
	}
	if len(got.Warnings) != 0 {
		t.Fatalf("warnings = %v", got.Warnings)
	}
	row, err := s.GetTask(ctx, "g1/c")
	if err != nil || row.Status != TaskPending || row.Title != "Title c" {
		t.Fatalf("row = %+v, %v", row, err)
	}
	deps, err := s.TaskDeps(ctx, "g1/c")
	if err != nil || !reflect.DeepEqual(deps, []string{"g1/a", "g1/b"}) {
		t.Fatalf("deps = %v, %v", deps, err)
	}
	goal, err := s.GetGoal(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	if goal.Status != GoalApproved {
		t.Fatalf("goal status = %s", goal.Status)
	}
	p, err := plan.Parse(goal.Plan)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Tasks) != 3 || p.Tasks[2].ID != "c" || !reflect.DeepEqual(p.Tasks[2].DependsOn, []string{"a", "b"}) {
		t.Fatalf("stored plan tasks = %+v", p.Tasks)
	}
	if kinds := addTaskEventKinds(t, s, "g1/c"); !reflect.DeepEqual(kinds, []string{"task-created", "task-added"}) {
		t.Fatalf("events = %v", kinds)
	}
	evs, err := s.TaskEvents(ctx, "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if e := evs[1]; e.GoalID != g || !strings.Contains(string(e.Data), `"title":"Title c"`) {
		t.Fatalf("task-added event = %+v", e)
	}
	if n := addTaskGoalStatusEvents(t, s, g); n != 1 {
		t.Fatalf("goal-status events = %d, want only the approval", n)
	}
}

func TestAddGoalTaskBeyondTwelveTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	for i := 0; i < 12; i++ {
		if _, err := s.AddGoalTask(ctx, g, addTaskSpec("t"+string(rune('a'+i))), "", plan.Toolchain{}); err != nil {
			t.Fatalf("add %d: %v", i, err)
		}
	}
}

func TestAddGoalTaskReopensDoneGoal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalDone)
	if _, err := s.DB().Exec(`UPDATE goals SET reason = 'all done' WHERE id = ?`, g); err != nil {
		t.Fatal(err)
	}
	before := addTaskGoalStatusEvents(t, s, g)
	if _, err := s.AddGoalTask(ctx, g, addTaskSpec("c"), "", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	goal, err := s.GetGoal(ctx, g)
	if err != nil {
		t.Fatal(err)
	}
	if goal.Status != GoalApproved || goal.Reason != "" {
		t.Fatalf("goal = %s (%q), want approved with no reason", goal.Status, goal.Reason)
	}
	if n := addTaskGoalStatusEvents(t, s, g); n != before+1 {
		t.Fatalf("goal-status events = %d, want %d", n, before+1)
	}
}

func TestAddGoalTaskKeepsRunningAndBlockedGoalStatus(t *testing.T) {
	t.Parallel()
	for _, st := range []string{GoalRunning, GoalBlocked} {
		ctx := context.Background()
		s := newStore(t)
		g := addTaskGoal(t, s, st)
		before := addTaskGoalStatusEvents(t, s, g)
		if _, err := s.AddGoalTask(ctx, g, addTaskSpec("c"), "", plan.Toolchain{}); err != nil {
			t.Fatalf("%s: %v", st, err)
		}
		goal, err := s.GetGoal(ctx, g)
		if err != nil {
			t.Fatal(err)
		}
		if goal.Status != st {
			t.Fatalf("goal status = %s, want %s", goal.Status, st)
		}
		if n := addTaskGoalStatusEvents(t, s, g); n != before {
			t.Fatalf("%s: goal-status events %d -> %d", st, before, n)
		}
	}
}

func TestAddGoalTaskRefusesDraftAndLandedGoals(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	draft, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	addTaskRefused(t, s, draft.ID, addTaskSpec("c"), "edit the draft with `mill plan edit "+draft.ID+"`")

	s2 := newStore(t)
	g := addTaskGoal(t, s2, GoalLanded)
	addTaskRefused(t, s2, g, addTaskSpec("c"), "plan a new goal")
}

func TestAddGoalTaskRefusesUnknownGoal(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	_, err := s.AddGoalTask(context.Background(), "g9", addTaskSpec("c"), "", plan.Toolchain{})
	if !errors.Is(err, ErrNotFound) || !strings.Contains(err.Error(), "g9") {
		t.Fatalf("err = %v, want not found naming g9", err)
	}
}

func TestAddGoalTaskRefusesBadDependencies(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)

	unknown := addTaskSpec("c")
	unknown.DependsOn = []string{"zz"}
	addTaskRefused(t, s, g, unknown, `task "c": depends_on "zz" is not a task in the plan`)

	self := addTaskSpec("c")
	self.DependsOn = []string{"c"}
	addTaskRefused(t, s, g, self, `task "c": depends_on lists the task itself`)

	twice := addTaskSpec("c")
	twice.DependsOn = []string{"a", "a"}
	addTaskRefused(t, s, g, twice, `task "c": depends_on lists "a" twice`)
}

func TestAddGoalTaskRefusesCycle(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	// A plan JSON whose task a depends on a not-yet-added task c: adding c depending on b
	// closes the cycle a -> c -> b -> a.
	var raw string
	if err := s.DB().QueryRow(`SELECT plan FROM goals WHERE id = ?`, g).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	p, err := plan.Parse([]byte(raw))
	if err != nil {
		t.Fatal(err)
	}
	p.Tasks[0].DependsOn = []string{"c"}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB().Exec(`UPDATE goals SET plan = ? WHERE id = ?`, string(b), g); err != nil {
		t.Fatal(err)
	}
	c := addTaskSpec("c")
	c.DependsOn = []string{"b"}
	addTaskRefused(t, s, g, c, "dependency cycle")
}

func TestAddGoalTaskRefusesDroppedDependency(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	addTaskSetStatus(t, s, "g1/a", TaskDropped)
	c := addTaskSpec("c")
	c.DependsOn = []string{"a"}
	addTaskRefused(t, s, g, c, `"a"`, "dropped", "depends_on")
}

func TestAddGoalTaskAllowsLandedDependency(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalRunning)
	addTaskSetStatus(t, s, "g1/a", TaskLanded)
	c := addTaskSpec("c")
	c.DependsOn = []string{"a"}
	got, err := s.AddGoalTask(ctx, g, c, "", plan.Toolchain{})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got.DependsOn, []string{"g1/a"}) {
		t.Fatalf("DependsOn = %v", got.DependsOn)
	}
}

func TestAddGoalTaskRefusesDuplicateID(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	addTaskRefused(t, s, g, addTaskSpec("a"), `task "a": id is used by 2 tasks`)

	// A task row missing from the plan JSON still reserves its id.
	if _, err := s.DB().Exec(`INSERT INTO tasks (id, goal_id, title, kind, spec, acceptance, checks, owns, size, status, created_at, updated_at)
		VALUES ('g1/x', 'g1', 'x', 'docs', 's', '[]', '[]', '[]', 'S', 'pending', 'x', 'x')`); err != nil {
		t.Fatal(err)
	}
	addTaskRefused(t, s, g, addTaskSpec("x"), `task "x"`, "g1/x", "already")
}

func TestAddGoalTaskRefusesImplementTaskWithoutChecks(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)
	c := addTaskSpec("c")
	c.Checks = nil
	addTaskRefused(t, s, g, c, `task "c": an implement task needs at least one check`)
}

func TestAddGoalTaskWarnsAboutOverlapWithUnfinishedTasksOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalRunning)

	c := addTaskSpec("c")
	c.Owns = []string{"b.go"}
	got, err := s.AddGoalTask(ctx, g, c, "make check", plan.Toolchain{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], `"b" and "c" own overlapping paths`) {
		t.Fatalf("warnings = %v, want one overlap of b and c", got.Warnings)
	}

	addTaskSetStatus(t, s, "g1/b", TaskVerified)
	d := addTaskSpec("d")
	d.Owns = []string{"b.go"}
	got, err = s.AddGoalTask(ctx, g, d, "make check", plan.Toolchain{})
	if err != nil {
		t.Fatal(err)
	}
	// d still overlaps the pending c, but not the verified b; c vs b is not about d.
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], `"c" and "d"`) {
		t.Fatalf("warnings = %v, want only the overlap of c and d", got.Warnings)
	}
}

func TestAddGoalTaskOmitsWarningsAboutOtherTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)

	// c overlaps the pending b, so the plan now has an unfinished pair that warns.
	c := addTaskSpec("c")
	c.Owns = []string{"b.go"}
	if _, err := s.AddGoalTask(ctx, g, c, "make check", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}

	e := addTaskSpec("e")
	got, err := s.AddGoalTask(ctx, g, e, "make check", plan.Toolchain{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Warnings) != 0 {
		t.Fatalf("warnings = %v, want none: the b/c overlap does not involve e", got.Warnings)
	}
}

func TestAddGoalTaskIgnoresIDThatIsOnlyAPathSegmentOfAWarning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalApproved)

	// x and y are pending and both own internal/store/**: their overlap warns on every add.
	x, y := addTaskSpec("x"), addTaskSpec("y")
	x.Owns = []string{"internal/store/**"}
	y.Owns = []string{"internal/store/**"}
	for _, sp := range []taskspec.Spec{x, y} {
		if _, err := s.AddGoalTask(ctx, g, sp, "make check", plan.Toolchain{}); err != nil {
			t.Fatal(err)
		}
	}

	// "store" is a path segment of the x/y warning but not a task that warning names.
	got, err := s.AddGoalTask(ctx, g, addTaskSpec("store"), "make check", plan.Toolchain{})
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Warnings) != 0 {
		t.Fatalf("warnings = %v, want none: the x/y overlap does not involve task store", got.Warnings)
	}
}

func TestAddGoalTaskWarnsAboutBroadCheckWhenGateCoversIt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := addTaskGoal(t, s, GoalRunning)

	tc := plan.Toolchain{
		Covering:    []config.CheckRule{{Pattern: `^make check`}},
		Broad:       []config.CheckRule{{Pattern: `^go test \./\.\.\.`}},
		NarrowCheck: "go test -run X ./x/",
	}
	c := addTaskSpec("c")
	c.Checks = []string{"go test ./..."}
	got, err := s.AddGoalTask(ctx, g, c, "make check", tc)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], `task "c" check "go test ./..." is a broad test run`) {
		t.Fatalf("warnings = %v, want one broad-check warning for c", got.Warnings)
	}
}
