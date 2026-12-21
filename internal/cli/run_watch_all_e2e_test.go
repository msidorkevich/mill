//go:build e2e

package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rwaChainPlan is a goal of two tasks: a writes w.txt, b writes x.txt on top of a.
const rwaChainPlan = `{
  "goal": "Chain",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write w.txt", "acceptance": ["w.txt exists"],
     "checks": ["test -f w.txt"], "owns": ["w.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write x.txt", "acceptance": ["x.txt exists"],
     "checks": ["test -f x.txt"], "owns": ["x.txt"], "depends_on": ["a"], "size": "S"}
  ]
}`

// rwaFanInScript has fake steps for every task of g1 (fanInPlan).
const rwaFanInScript = `"g1/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
 "g1/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
 "g1/c": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"c.txt": "c\n"}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`

// rwaRepo makes a repo with publish = "auto", a bare remote, g1 (fanInPlan) approved, and
// plans g2 (rwaChainPlan) and g3 (waSecondPlan) added as drafts. withG1 adds fake steps for
// g1's tasks; without them g1 must not run.
func rwaRepo(t *testing.T, withG1 bool) (root, bare string) {
	t.Helper()
	steps := `"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `, "g2/b": ` + taskSteps(`{"x.txt": "x\n"}`) +
		`, "g3/a": ` + taskSteps(`{"v.txt": "v\n"}`)
	if withG1 {
		steps = rwaFanInScript + ", " + steps
	}
	root = goalRepo(t, `{"tasks": {`+steps+`}}`, "publish = \"auto\"\n")
	for _, p := range []string{rwaChainPlan, waSecondPlan} {
		if r := run(t, root, nil, "plan", "--file", writePlan(t, p)); r.code != ExitOK {
			t.Fatalf("plan: %+v", r)
		}
	}
	return root, addRemote(t, root)
}

// rwaApproveRun approves goal and runs it without watching.
func rwaApproveRun(t *testing.T, root, goal string) {
	t.Helper()
	if goal != "g1" {
		if r := run(t, root, nil, "plan", "approve", goal); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", goal, r)
		}
	}
	if r := rwRun(t, context.Background(), root, nil, "run", goal, "--no-watch"); r.code != ExitOK {
		t.Fatalf("run %s --no-watch: %+v", goal, r)
	}
}

// rwaRun runs mill with watching enabled, millisecond merge waits and the given keep wait.
func rwaRun(t *testing.T, ctx context.Context, root string, wait func(context.Context, time.Duration) bool, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, MergeWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }, RunWatch: true}
	code := Run(ctx, env, args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// rwaMerger merges the reviews of published tasks on the forge of bare, each once.
type rwaMerger struct {
	t      *testing.T
	s      *store.Store
	bare   string
	forge  string
	merged map[string]bool
}

func newRwaMerger(t *testing.T, root, bare string) *rwaMerger {
	return &rwaMerger{t: t, s: openTestStore(t, root), bare: bare, merged: map[string]bool{}}
}

// merge merges the review of each of ids that is published and not merged yet.
func (m *rwaMerger) merge(ids ...string) {
	m.t.Helper()
	for _, id := range ids {
		if m.merged[id] {
			continue
		}
		if st, _ := statusOf(m.t, m.s, id); st != store.TaskPublished {
			continue
		}
		if m.forge == "" {
			m.forge = forge(m.t, m.bare)
		}
		mergeReview(m.t, m.forge, id)
		m.merged[id] = true
	}
}

// rwaWantStatus fails unless each task of ids has status want.
func rwaWantStatus(t *testing.T, s *store.Store, want string, out string, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if st, _ := statusOf(t, s, id); st != want {
			t.Errorf("%s = %s, want %s\n%s", id, st, want, out)
		}
	}
}

// rwaWantGoal fails unless goal has status want.
func rwaWantGoal(t *testing.T, s *store.Store, goal, want string) {
	t.Helper()
	g, err := s.GetGoal(context.Background(), goal)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != want {
		t.Errorf("goal %s = %s, want %s", goal, g.Status, want)
	}
}

func TestRunWithGoalWatchesOtherPublishedGoalUntilItLands(t *testing.T) {
	t.Parallel()
	root, bare := rwaRepo(t, true)
	// g1/a and g1/b are published; g1/c, on top of both, waits in the approval queue.
	rwaApproveRun(t, root, "g1")
	s := openTestStore(t, root)
	rwaWantStatus(t, s, store.TaskPublished, "", "g1/a", "g1/b")
	rwaWantStatus(t, s, store.TaskVerified, "", "g1/c")
	for _, g := range []string{"g2", "g3"} {
		if r := run(t, root, nil, "plan", "approve", g); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", g, r)
		}
	}
	m := newRwaMerger(t, root, bare)
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	sawQueuedPublished := false
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			rwaWantStatus(t, s, store.TaskPublished, "", "g3/a")
			m.merge("g1/a", "g1/b")
		}
		a, _ := statusOf(t, s, "g1/a")
		b, _ := statusOf(t, s, "g1/b")
		if a == store.TaskLanded && b == store.TaskLanded {
			if st, _ := statusOf(t, s, "g1/c"); st == store.TaskPublished {
				sawQueuedPublished = true
			}
			m.merge("g1/c", "g3/a")
		}
		if hung() {
			t.Error("the run kept watching after every review was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwaRun(t, context.Background(), root, wait, "run", "g3")
	if r.code != ExitOK {
		t.Fatalf("run g3: %+v", r)
	}
	for _, want := range []string{"Done: all tasks are published or queued to publish (review branches review/g3/*).",
		"Watching g1, g3 until they land (every 1m0s); Ctrl-C to stop.", "Landed: g1", "Landed: g3",
		"Nothing left to watch: no goal of this repository is published and unlanded."} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if !sawQueuedPublished {
		t.Errorf("g1/c was not published after g1/a and g1/b landed:\n%s", r.stdout)
	}
	rwaWantStatus(t, s, store.TaskLanded, r.stdout, "g1/a", "g1/b", "g1/c", "g3/a")
	rwaWantGoal(t, s, "g1", store.GoalLanded)
	rwaWantGoal(t, s, "g3", store.GoalLanded)
	// g2 was approved before the run, but the run was limited to g3: none of g2's tasks started.
	rwaWantStatus(t, s, store.TaskPending, r.stdout, "g2/a", "g2/b")
}

func TestRunMergeTimerLandsAndRestacksAfterTheWorkWithoutPhaseChange(t *testing.T) {
	t.Parallel()
	// g1/a and g1/b publish; g1/c, on top of both, waits in the queue until they land.
	root, bare := rwaRepo(t, true)
	s := openTestStore(t, root)
	m := newRwaMerger(t, root, bare)
	hang := testenv.HangContext(t)
	await := func(what string, ok func() bool) {
		// It runs in the keep wait, which may not be the test goroutine: Errorf, not Fatalf.
		if !runwPoll(hang, ok) {
			t.Errorf("%s did not happen while the run's loop waited, before the test binary's deadline", what)
		}
	}
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		// The loop itself is held here in its first wait: only the merge timer can act.
		if waits++; waits == 1 {
			m.merge("g1/a", "g1/b")
			await("the restack of g1/c onto main", func() bool {
				st, _ := statusOf(t, s, "g1/c")
				_, base := rmrHead(t, s, "g1/c")
				return st == store.TaskPublished && base == "main"
			})
			m.merge("g1/c")
			await("the landing of g1", func() bool {
				g, err := s.GetGoal(context.Background(), "g1")
				return err == nil && g.Status == store.GoalLanded
			})
		}
		return waits < 50 && rwSleep(ctx)
	}
	r := rwaRun(t, context.Background(), root, wait, "run", "g1")
	if r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	rwaWantStatus(t, s, store.TaskLanded, r.stdout, "g1/a", "g1/b", "g1/c")
	_, after, ok := strings.Cut(r.stdout, "Done: all tasks are published or queued to publish")
	// The merge timer's own lines may come between the last two.
	if !ok || strings.Contains(after, "Watching") || !strings.Contains(after, "Landed: g1\n") || !strings.Contains(after, "Nothing left to watch") {
		t.Errorf("want the summary, then g1 landing and the end of the run without a phase change:\n%s", r.stdout)
	}
	if waits != 1 {
		t.Errorf("keep waits = %d, want the run to end once g1 landed in the first", waits)
	}
}

func TestRunWithNothingToRunWatchesPublishedGoalsUntilAllLand(t *testing.T) {
	t.Parallel()
	root, bare := rwaRepo(t, true)
	rwaApproveRun(t, root, "g1")
	rwaApproveRun(t, root, "g3")
	s := openTestStore(t, root)
	m := newRwaMerger(t, root, bare)
	ids := []string{"g1/a", "g1/b", "g1/c", "g3/a"}
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		m.merge(ids...)
		if hung() {
			t.Error("the run kept watching after every review was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwaRun(t, context.Background(), root, wait, "run")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	for _, want := range []string{"Nothing to run: no approved goal or queued task is ready.",
		"Watching g1, g3 until they land", "Landed: g1", "Landed: g3",
		"Nothing left to watch: no goal of this repository is published and unlanded."} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	rwaWantStatus(t, s, store.TaskLanded, r.stdout, ids...)
	rwaWantGoal(t, s, "g1", store.GoalLanded)
	rwaWantGoal(t, s, "g3", store.GoalLanded)
}

func TestRunWithoutGoalStartsGoalApprovedDuringWatchAndWatchesIt(t *testing.T) {
	t.Parallel()
	root, bare := rwaRepo(t, true)
	rwaApproveRun(t, root, "g1")
	s := openTestStore(t, root)
	m := newRwaMerger(t, root, bare)
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		switch {
		case waits == 1:
			// Another process approves g3 while g1 is watched.
			if r := run(t, root, nil, "plan", "approve", "g3"); r.code != ExitOK {
				t.Errorf("approve g3: %+v", r)
			}
		case waits > 1:
			if st, _ := statusOf(t, s, "g3/a"); st == store.TaskPublished || st == store.TaskLanded {
				m.merge("g1/a", "g1/b", "g1/c", "g3/a")
			}
		}
		if hung() {
			t.Error("the run kept watching after every review was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwaRun(t, context.Background(), root, wait, "run")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	for _, want := range []string{"Watching g1 until it lands", "Goal g3 has new tasks; running them.",
		"Watching g1, g3 until they land", "Landed: g3"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	rwaWantStatus(t, s, store.TaskLanded, r.stdout, "g1/a", "g1/b", "g1/c", "g3/a")
	rwaWantGoal(t, s, "g3", store.GoalLanded)
}

func TestRunWithGoalTakesInGoalApprovedDuringWatch(t *testing.T) {
	t.Parallel()
	root, bare := rwaRepo(t, false)
	rwaApproveRun(t, root, "g3")
	s := openTestStore(t, root)
	m := newRwaMerger(t, root, bare)
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
				t.Errorf("approve g2: %+v", r)
			}
		} else if st, _ := statusOf(t, s, "g2/b"); st == store.TaskPublished || st == store.TaskLanded {
			m.merge("g3/a", "g2/a", "g2/b")
		}
		if hung() {
			t.Error("the run kept watching after every review was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwaRun(t, context.Background(), root, wait, "run", "g3")
	if r.code != ExitOK {
		t.Fatalf("run g3: %+v", r)
	}
	for _, want := range []string{"goal g2: approved while this run is alive; it joins the run", "Landed: g2", "Landed: g3"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	rwaWantStatus(t, s, store.TaskLanded, r.stdout, "g3/a", "g2/a", "g2/b")
	// A goal nobody approved is left alone.
	rwaWantStatus(t, s, store.TaskPending, r.stdout, "g1/a", "g1/b", "g1/c")
}

// rwaFailKeeperPass makes the keeper pass of every goal for which fail reports true fail. Tests
// that use it are not parallel: they replace keeperPassFn, which parallel tests only read after
// it is restored.
func rwaFailKeeperPass(t *testing.T, fail func(goal string) bool) {
	t.Helper()
	orig := keeperPassFn
	keeperPassFn = func(ctx context.Context, o keeper.Options) (keeper.Result, error) {
		if fail(o.Goal) {
			return keeper.Result{}, errors.New("rwa injected failure")
		}
		return orig(ctx, o)
	}
	t.Cleanup(func() { keeperPassFn = orig })
}

func TestRunWatchGoesOnWhenOneGoalsKeeperPassFails(t *testing.T) {
	root, bare := waSetupTwoGoals(t)
	var g2Fails atomic.Bool
	g2Fails.Store(true)
	rwaFailKeeperPass(t, func(goal string) bool { return goal == "g2" && g2Fails.Load() })
	s := openTestStore(t, root)
	m := newRwaMerger(t, root, bare)
	hung := runwHung(t) // only a hung watch gets this far
	waits, waitsAfterG3 := 0, 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			m.merge("g3/a")
		}
		if g, err := s.GetGoal(context.Background(), "g3"); err == nil && g.Status == store.GoalLanded {
			// The watch goes on after g3 landed while g2's passes still fail.
			if waitsAfterG3++; waitsAfterG3 == 3 {
				g2Fails.Store(false)
				m.merge("g2/a")
			}
		}
		if hung() {
			t.Error("the run kept watching after every review was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwaRun(t, context.Background(), root, wait, "run", "g3")
	if r.code != ExitOK {
		t.Fatalf("run g3: %+v", r)
	}
	if !strings.Contains(r.stderr, "mill run: g2: rwa injected failure; the watch goes on with the other goals") {
		t.Errorf("stderr does not report g2's failed pass:\n%s", r.stderr)
	}
	l3, l2 := strings.Index(r.stdout, "Landed: g3"), strings.Index(r.stdout, "Landed: g2")
	if l3 < 0 || l2 < l3 {
		t.Errorf("output does not show g3 landing, then g2:\n%s", r.stdout)
	}
	if waitsAfterG3 < 3 {
		t.Errorf("keep waits after g3 landed = %d, want the watch to go on for g2", waitsAfterG3)
	}
	rwaWantStatus(t, s, store.TaskLanded, r.stdout, "g2/a", "g3/a")
	rwaWantGoal(t, s, "g2", store.GoalLanded)
	rwaWantGoal(t, s, "g1", store.GoalApproved)
}

func TestRunMergeTimerLandsMergesOfOtherGoalsWithGoalArgument(t *testing.T) {
	root, bare := waSetupTwoGoals(t)
	// No keeper pass lands anything: only the merge timer can.
	rwaFailKeeperPass(t, func(string) bool { return true })
	s := openTestStore(t, root)
	// The run ends early only when the test binary is about to reach its deadline: then the
	// assertions below name what did not happen.
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	m := newRwaMerger(t, root, bare)
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			m.merge("g2/a")
		}
		// Cancel only once goal g2 itself has landed, not merely its task.
		if g, err := s.GetGoal(context.Background(), "g2"); err == nil && g.Status == store.GoalLanded {
			cancel()
		}
		return rwSleep(ctx)
	}
	r := rwaRun(t, ctx, root, wait, "run", "g3")
	if r.code != ExitOK {
		t.Fatalf("run g3: %+v", r)
	}
	if !strings.Contains(r.stdout, "g2/a: merged on the forge; landed") {
		t.Errorf("the merge timer did not land g2/a:\n%s", r.stdout)
	}
	rwaWantStatus(t, s, store.TaskLanded, r.stdout, "g2/a")
	// Landing g2's last task lands g2 itself, so only g3 is left unlanded.
	if !strings.Contains(r.stdout, "g2: every task landed; goal landed") {
		t.Errorf("the merge timer did not land goal g2:\n%s", r.stdout)
	}
	rwaWantGoal(t, s, "g2", store.GoalLanded)
	if !strings.Contains(r.stdout, "Stopped watching g3; it has not landed yet. Run `mill run` or `mill keep --watch` to watch it again.") {
		t.Errorf("output does not say which goals were still unlanded:\n%s", r.stdout)
	}
}
