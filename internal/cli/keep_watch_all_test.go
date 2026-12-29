package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

const waSecondPlan = `{
  "goal": "Second",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write v.txt", "acceptance": ["v.txt exists"],
     "checks": ["test -f v.txt"], "owns": ["v.txt"], "depends_on": [], "size": "S"}
  ]
}`

// waSetupTwoGoals makes a repo with publish = "auto" and a bare remote, where goal g1 is
// approved but not run and goals g2 (w.txt) and g3 (v.txt) each have one published task.
func waSetupTwoGoals(t *testing.T) (root, bare string) {
	t.Helper()
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `, "g3/a": ` + taskSteps(`{"v.txt": "v\n"}`) + `}}`
	root = goalRepo(t, script, "publish = \"auto\"\n")
	for _, p := range []string{rwPlan, waSecondPlan} {
		if r := run(t, root, nil, "plan", "--file", writePlan(t, p)); r.code != ExitOK {
			t.Fatalf("plan: %+v", r)
		}
	}
	for _, g := range []string{"g2", "g3"} {
		if r := run(t, root, nil, "plan", "approve", g); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", g, r)
		}
	}
	bare = addRemote(t, root)
	for _, g := range []string{"g2", "g3"} {
		if r := rwRun(t, context.Background(), root, nil, "run", g, "--no-watch"); r.code != ExitOK {
			t.Fatalf("run %s: %+v", g, r)
		}
	}
	for _, id := range []string{"g2/a", "g3/a"} {
		if st := waTaskStatus(t, root, id); st != store.TaskPublished {
			t.Fatalf("%s is %s after the run, want published", id, st)
		}
	}
	return root, bare
}

// waTaskStatus returns the stored status of task id.
func waTaskStatus(t *testing.T, root, id string) string {
	t.Helper()
	task, err := openTestStore(t, root).GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task.Status
}

// waRepoStore opens root's store scoped to the repository at repoRoot.
func waRepoStore(t *testing.T, root, repoRoot string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), project.PathsAt(root).DB, store.Options{Repo: store.Repo{Root: repoRoot}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// waVerify moves pending task id through running to verified.
func waVerify(t *testing.T, s *store.Store, id string) {
	t.Helper()
	for _, st := range []string{store.TaskRunning, store.TaskVerified} {
		if err := s.SetTaskStatus(context.Background(), id, st, "", ""); err != nil {
			t.Fatal(err)
		}
	}
}

// waWatch returns the keeper watch of goal ("" for every goal) stored for root.
func waWatch(t *testing.T, root, goal string) store.KeeperWatch {
	t.Helper()
	ws := cwrWatches(t, root)
	// The newest: the per-goal record of `mill run <goal>`, made after the run's own record.
	i := -1
	for j, w := range ws {
		if w.GoalID == goal {
			i = j
		}
	}
	if i < 0 {
		t.Fatalf("keeper watches = %+v, want one of goal %q", ws, goal)
	}
	return ws[i]
}

func TestKeepWatchGoalsListsUnlandedGoalsWithReadyTasks(t *testing.T) {
	t.Parallel()
	root, _ := waSetupTwoGoals(t)
	ctx := context.Background()
	id, err := project.RepoIdentity(ctx, root, "origin")
	if err != nil {
		t.Fatal(err)
	}
	// g4: approved, its task verified (queued to publish once approved); g5: a draft.
	if r := run(t, root, nil, "plan", "--file", writePlan(t, waSecondPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g4"); r.code != ExitOK {
		t.Fatalf("approve g4: %+v", r)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, waSecondPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	s := waRepoStore(t, root, id.Root)
	waVerify(t, s, "g4/a")
	// g3 has landed.
	if err := s.SetGoalStatus(ctx, "g3", store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	// A goal of another repository in the same store, with a verified task.
	other := waRepoStore(t, root, t.TempDir())
	g, err := other.CreateGoal(ctx, "Other", nil)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.Parse([]byte(rwPlan))
	if err != nil {
		t.Fatal(err)
	}
	if err := other.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	waVerify(t, other, g.ID+"/a")

	goals, err := watchedGoals(ctx, s)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, g := range goals {
		ids = append(ids, g.ID)
	}
	if want := []string{"g2", "g4"}; !slices.Equal(ids, want) {
		t.Errorf("watched goals = %v, want %v (g1 pending, g3 landed, g5 draft, %s another repository's)", ids, want, g.ID)
	}
}

// Not parallel: it replaces keeperPassFn, which parallel tests only read after it is restored.
func TestKeepWatchGoesOnWithOtherGoalsWhenOneGoalsPassFails(t *testing.T) {
	root, bare := waSetupTwoGoals(t)
	orig := keeperPassFn
	keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
		if o.Goal == "g2" {
			return keeper.Result{}, errors.New("wa injected failure")
		}
		if o.Goal == "" {
			t.Error("the watch of every goal ran an unscoped keeper pass")
		}
		return orig(ctx, o)
	}
	t.Cleanup(func() { keeperPassFn = orig })

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if waits == 1 {
			if w := waWatch(t, root, "g2"); !strings.Contains(w.PassError, "wa injected failure") || w.PassRunning {
				t.Errorf("g2's watch after the first pass = %+v, want its own failed pass", w)
			}
			if w := waWatch(t, root, "g3"); w.PassError != "" || !slices.Contains(w.Actions, "checked merges") {
				t.Errorf("g3's watch after the first pass = %+v, want a pass without error", w)
			}
			mergeReview(t, forge(t, bare), "g3/a")
		}
		if waits == 3 {
			cancel()
		}
		return rwSleep(ctx)
	}
	r := cwrRun(t, ctx, root, wait, cwrNewClock().now, "keep", "--watch", "--interval", "10s")
	if r.code != ExitOK {
		t.Fatalf("keep --watch: %+v", r)
	}
	if waits != 3 {
		t.Errorf("waits = %d, want 3: the watch goes on until interrupted", waits)
	}
	line := "mill keep: g2: wa injected failure; the watch goes on with the other goals; fix the cause or run `mill keep g2`"
	if n := strings.Count(r.stderr, line); n != 3 {
		t.Errorf("stderr holds the g2 failure %d times, want once per pass (3):\n%s", n, r.stderr)
	}
	if !strings.Contains(r.stdout, "Goal g3:") || !strings.Contains(r.stdout, "Landed:\n  g3/a") {
		t.Errorf("stdout lacks g3's pass landing g3/a:\n%s", r.stdout)
	}
	var combined string
	for _, l := range strings.Split(r.stdout, "\n") {
		if strings.HasPrefix(l, "Combined check: passed (2 branches merged:") {
			combined = l
			break
		}
	}
	if !strings.Contains(combined, "g2/a") || !strings.Contains(combined, "g3/a") {
		t.Errorf("no combined check covered the branches of both goals:\n%s", r.stdout)
	}
	if st := waTaskStatus(t, root, "g3/a"); st != store.TaskLanded {
		t.Errorf("g3/a is %s, want landed", st)
	}
	if st := waTaskStatus(t, root, "g2/a"); st != store.TaskPublished {
		t.Errorf("g2/a is %s, want published", st)
	}

	all := waWatch(t, root, "")
	if all.PassError != "" || all.StopReason != watchInterrupted || all.StoppedAt.IsZero() {
		t.Errorf("watch of every goal = %+v, want stopped as interrupted without error", all)
	}
	g2 := waWatch(t, root, "g2")
	if !strings.Contains(g2.PassError, "wa injected failure") || g2.StopReason != watchInterrupted || g2.PassEndedAt.IsZero() {
		t.Errorf("g2's watch = %+v, want its own failure, stopped as interrupted", g2)
	}
	g3 := waWatch(t, root, "g3")
	if g3.PassError != "" || g3.StopReason != watchLanded || g3.StoppedAt.IsZero() {
		t.Errorf("g3's watch = %+v, want no error, stopped as landed", g3)
	}
}
