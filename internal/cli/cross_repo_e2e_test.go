//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests drive two temporary repositories, A and B, that share one temporary store
// through Env.StorePath and run the fake runner. Each `mill run` is cli.Run in a goroutine;
// tasks are held in their gate by a check that waits for a release file, and the test polls
// both repositories' state with a deadline instead of sleeping.

// crossRepoPair is two initialized repositories on one shared store.
type crossRepoPair struct {
	shared string
	a, b   string
	s      *store.Store // the shared store, not scoped to a repository
}

// crossRepoNew makes repositories A and B on a fresh shared store, each with a commit on
// main, the fake runner reading its own script and parallel as its parallelism config lines.
func crossRepoNew(t *testing.T, scriptA, scriptB, parallel string) *crossRepoPair {
	t.Helper()
	shared := sharedStorePath(t)
	p := &crossRepoPair{shared: shared}
	p.a = crossRepoInit(t, shared, scriptA, parallel)
	p.b = crossRepoInit(t, shared, scriptB, parallel)
	p.s = sharedStoreOpen(t, shared, store.Repo{})
	return p
}

// crossRepoInit runs mill init in a fresh repository against shared and writes its config
// and fake script.
func crossRepoInit(t *testing.T, shared, script, parallel string) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := crossRepoRun(t, shared, root, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
publish = "manual"
` + parallel + `worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	return root
}

// crossRepoRun runs mill in root against the shared store with millisecond polling.
func crossRepoRun(t *testing.T, shared, root string, args ...string) result {
	t.Helper()
	return runEnv(t, root, Env{StorePath: shared, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}, args...)
}

// crossRepoPlan plans body in root and returns the new goal's ID, read from the store.
func crossRepoPlan(t *testing.T, p *crossRepoPair, root, body string) string {
	t.Helper()
	before := crossRepoGoalIDs(t, p.s)
	if r := crossRepoRun(t, p.shared, root, "plan", "--file", writePlan(t, body)); r.code != ExitOK {
		t.Fatalf("plan in %s: %+v", root, r)
	}
	var added []string
	for id := range crossRepoGoalIDs(t, p.s) {
		if !before[id] {
			added = append(added, id)
		}
	}
	if len(added) != 1 {
		t.Fatalf("plan in %s added goals %v, want one", root, added)
	}
	return added[0]
}

// crossRepoApprove plans and approves body in root and returns the goal's ID.
func crossRepoApprove(t *testing.T, p *crossRepoPair, root, body string) string {
	t.Helper()
	id := crossRepoPlan(t, p, root, body)
	if r := crossRepoRun(t, p.shared, root, "plan", "approve", id); r.code != ExitOK {
		t.Fatalf("plan approve %s in %s: %+v", id, root, r)
	}
	return id
}

// crossRepoGoalIDs is the set of goal IDs in the shared store.
func crossRepoGoalIDs(t *testing.T, s *store.Store) map[string]bool {
	t.Helper()
	goals, err := s.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ids := map[string]bool{}
	for _, g := range goals {
		ids[g.ID] = true
	}
	return ids
}

// crossRepoTask is one plan task: it writes file, and its check runs pre (if any) first.
type crossRepoTask struct {
	id, file, pre string
}

// crossRepoPlanBody renders a plan whose tasks write their file and check it after pre.
func crossRepoPlanBody(t *testing.T, goal string, tasks ...crossRepoTask) string {
	t.Helper()
	pl := plan.Plan{Goal: goal, Assumptions: []string{}}
	for _, x := range tasks {
		check := "test -f " + x.file
		if x.pre != "" {
			check = x.pre + "; " + check
		}
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: x.id, Title: x.id, Kind: "implement", Spec: "write " + x.file,
			Acceptance: []string{x.file + " exists"}, Checks: []string{check}, Owns: []string{x.file}, DependsOn: []string{}, Size: "S"})
	}
	b, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// crossRepoStart starts `mill run` in root against the shared store. At cleanup every
// barrier of g is released and the run is waited for, so no run outlives its test.
func crossRepoStart(t *testing.T, p *crossRepoPair, root string, g *gates) *asyncRun {
	t.Helper()
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(context.Background(), Env{Stdout: stdout, Stderr: stderr, Dir: root, StorePath: p.shared,
			SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}, []string{"run"})
	})
	t.Cleanup(func() {
		if err := os.WriteFile(filepath.Join(g.dir, "all"), nil, 0o644); err != nil {
			t.Error(err)
		}
		runwCleanupReceive(t, "mill run in "+root+" to end", runwOutput(r.stdout, r.stderr), r.done)
	})
	return r
}

// crossRepoWait waits until cond holds, failing with both runs' output at once when either
// run returns first, or when the test binary is about to reach its deadline.
func crossRepoWait(t *testing.T, ra, rb *asyncRun, what string, cond func() bool) {
	t.Helper()
	runwEventuallyUntil(t, what, func() string {
		return fmt.Sprintf("A stdout: %s\nA stderr: %s\nB stdout: %s\nB stderr: %s", ra.stdout, ra.stderr, rb.stdout, rb.stderr)
	}, sweEitherEnded(t, testenv.End{What: "mill run in A returned", C: ra.exited}, testenv.End{What: "mill run in B returned", C: rb.exited}), cond)
}

// sweEitherEnded is an End closed once a or b has ended.
func sweEitherEnded(t *testing.T, a, b testenv.End) testenv.End {
	t.Helper()
	c := make(chan struct{})
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop) })
	go func() {
		select {
		case <-a.C:
		case <-b.C:
		case <-stop:
			return
		}
		close(c)
	}()
	return testenv.End{What: a.What + " or " + b.What, C: c}
}

// crossRepoBranches lists the branches of root under mill/.
func crossRepoBranches(t *testing.T, root string) []string {
	t.Helper()
	out, err := gitx.Run(context.Background(), root, "for-each-ref", "--format=%(refname:short)", "refs/heads/mill/")
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(out)
}

// crossRepoRefusal is the refusal a repository gives for goal id of the repository at root.
func crossRepoRefusal(id, root string) string {
	return (&store.OtherRepoError{Kind: "goal", ID: id, Root: root}).Error()
}

// crossRepoListed reports whether a `goal list` output has a row for goal id.
func crossRepoListed(out, id string) bool {
	for _, line := range strings.Split(out, "\n") {
		if f := strings.Fields(line); len(f) > 0 && f[0] == id {
			return true
		}
	}
	return false
}

func TestCrossRepoGoalIDsAreConsecutiveAcrossRepositories(t *testing.T) {
	t.Parallel()
	p := crossRepoNew(t, `{}`, `{}`, "")
	var got []string
	for i, root := range []string{p.a, p.b, p.a, p.b} {
		got = append(got, crossRepoPlan(t, p, root, crossRepoPlanBody(t, "goal "+itoa(i), crossRepoTask{id: "a", file: "a.txt"})))
	}
	want := []string{"g1", "g2", "g3", "g4"}
	if strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("goal IDs planned in A, B, A, B = %v, want %v", got, want)
	}
	for _, c := range []struct {
		id, root string
	}{{"g1", p.a}, {"g2", p.b}, {"g3", p.a}, {"g4", p.b}} {
		g, err := p.s.GetGoal(context.Background(), c.id)
		if err != nil {
			t.Fatal(err)
		}
		if g.Repo.Root != c.root {
			t.Errorf("goal %s has repository %q, want %q", c.id, g.Repo.Root, c.root)
		}
	}
}

func TestCrossRepoGoalListAndNeedsShowOnlyOwnGoals(t *testing.T) {
	t.Parallel()
	p := crossRepoNew(t, `{}`, `{}`, "")
	ga := crossRepoPlan(t, p, p.a, crossRepoPlanBody(t, "Goal of A", crossRepoTask{id: "a", file: "a.txt"}))
	gb := crossRepoPlan(t, p, p.b, crossRepoPlanBody(t, "Goal of B", crossRepoTask{id: "b", file: "b.txt"}))

	for _, c := range []struct {
		name, root, own, other, ownTitle, otherTitle string
	}{{"A", p.a, ga, gb, "Goal of A", "Goal of B"}, {"B", p.b, gb, ga, "Goal of B", "Goal of A"}} {
		l := crossRepoRun(t, p.shared, c.root, "goal", "list")
		if l.code != ExitOK {
			t.Fatalf("goal list in %s: %+v", c.name, l)
		}
		if !crossRepoListed(l.stdout, c.own) || !strings.Contains(l.stdout, c.ownTitle) {
			t.Errorf("goal list in %s lacks its goal %s:\n%s", c.name, c.own, l.stdout)
		}
		if crossRepoListed(l.stdout, c.other) || strings.Contains(l.stdout, c.otherTitle) {
			t.Errorf("goal list in %s shows the other repository's goal %s:\n%s", c.name, c.other, l.stdout)
		}

		// mill needs is the repository's status of what waits for the operator: its plan
		// to approve, never the other repository's.
		n := crossRepoRun(t, p.shared, c.root, "needs")
		if n.code != ExitOK {
			t.Fatalf("needs in %s: %+v", c.name, n)
		}
		if !strings.Contains(n.stdout, c.own) {
			t.Errorf("needs in %s lacks its plan %s:\n%s", c.name, c.own, n.stdout)
		}
		if strings.Contains(n.stdout, c.other) || strings.Contains(n.stdout, c.otherTitle) {
			t.Errorf("needs in %s shows the other repository's goal %s:\n%s", c.name, c.other, n.stdout)
		}
	}
}

func TestCrossRepoCommandsRefuseOtherRepositoryGoal(t *testing.T) {
	t.Parallel()
	p := crossRepoNew(t, `{}`, `{}`, "")
	crossRepoPlan(t, p, p.a, crossRepoPlanBody(t, "Goal of A", crossRepoTask{id: "a", file: "a.txt"}))
	gb := crossRepoPlan(t, p, p.b, crossRepoPlanBody(t, "Goal of B", crossRepoTask{id: "b", file: "b.txt"}))
	want := crossRepoRefusal(gb, p.b)

	for _, args := range [][]string{
		{"run", gb},
		{"keep", gb},
		{"review", "waves", "--goal", gb},
		{"plan", "approve", gb},
	} {
		r := crossRepoRun(t, p.shared, p.a, args...)
		if r.code == ExitOK {
			t.Errorf("mill %s in A succeeded: %+v", strings.Join(args, " "), r)
			continue
		}
		if !strings.Contains(r.stderr, want) {
			t.Errorf("mill %s in A: stderr = %q, want it to contain %q", strings.Join(args, " "), r.stderr, want)
		}
	}
	g, err := p.s.GetGoal(context.Background(), gb)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalDraft {
		t.Errorf("goal %s = %s after the refusals in A, want %s", gb, g.Status, store.GoalDraft)
	}
}

func TestCrossRepoConcurrentRunsClaimOnlyOwnTasks(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	// Four gate slots in both repositories, so every task of both can be held in its gate
	// at once and the two runs are seen working at the same time.
	parallel := "max_parallel = 2\nmax_parallel_gates = 4\nmax_in_flight = 2\n"
	p := crossRepoNew(t,
		schedScript(map[string]string{"g1/a": "a.txt", "g1/b": "b.txt"}),
		schedScript(map[string]string{"g2/a": "a.txt", "g2/b": "b.txt"}), parallel)
	ga := crossRepoApprove(t, p, p.a, crossRepoPlanBody(t, "Goal of A",
		crossRepoTask{id: "a", file: "a.txt", pre: g.hold("hold")}, crossRepoTask{id: "b", file: "b.txt", pre: g.hold("hold")}))
	gb := crossRepoApprove(t, p, p.b, crossRepoPlanBody(t, "Goal of B",
		crossRepoTask{id: "a", file: "a.txt", pre: g.hold("hold")}, crossRepoTask{id: "b", file: "b.txt", pre: g.hold("hold")}))
	if ga != "g1" || gb != "g2" {
		t.Fatalf("goals = %s, %s; want g1, g2", ga, gb)
	}
	idsA, idsB := []string{"g1/a", "g1/b"}, []string{"g2/a", "g2/b"}

	ra := crossRepoStart(t, p, p.a, g)
	rb := crossRepoStart(t, p, p.b, g)
	crossRepoWait(t, ra, rb, "every task of A and B held in its gate", func() bool {
		for _, id := range append(append([]string{}, idsA...), idsB...) {
			if st, ph := statusOf(t, p.s, id); st != store.TaskRunning || ph != store.PhaseGate {
				return false
			}
		}
		return true
	})
	g.release(t, "hold")

	for _, c := range []struct {
		name, root string
		r          *asyncRun
		own, other []string
		ownGoal    string
	}{{"A", p.a, ra, idsA, idsB, ga}, {"B", p.b, rb, idsB, idsA, gb}} {
		code := c.r.finish(t)
		out := c.r.stdout.String()
		if code != ExitOK {
			t.Fatalf("run in %s: code %d\nstdout: %s\nstderr: %s", c.name, code, out, c.r.stderr)
		}
		if !strings.Contains(out, "goal "+c.ownGoal+": done") {
			t.Errorf("run in %s does not report goal %s done:\n%s", c.name, c.ownGoal, out)
		}
		for _, id := range c.own {
			if !strings.Contains(out, id+": started\n") || !strings.Contains(out, id+": verified at ") {
				t.Errorf("run in %s did not start and verify its task %s:\n%s", c.name, id, out)
			}
			tk, err := p.s.GetTask(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if tk.Status != store.TaskVerified || tk.Repo.Root != c.root {
				t.Errorf("task %s = %s in %q, want %s in %q", id, tk.Status, tk.Repo.Root, store.TaskVerified, c.root)
			}
		}
		for _, id := range c.other {
			if strings.Contains(out, id) {
				t.Errorf("run in %s mentions the other repository's task %s:\n%s", c.name, id, out)
			}
		}
		branches := strings.Join(crossRepoBranches(t, c.root), " ")
		for _, id := range c.own {
			if !strings.Contains(branches, "mill/"+id) {
				t.Errorf("%s has no branch for its task %s: %s", c.name, id, branches)
			}
		}
		for _, id := range c.other {
			if strings.Contains(branches, "mill/"+id) {
				t.Errorf("%s has a branch for the other repository's task %s: %s", c.name, id, branches)
			}
		}
	}
}

func TestCrossRepoOneGateSlotNeverRunsTwoGatesAtOnce(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	// Each check takes a lock directory first; finding it taken means another gate is
	// running and leaves an overlap marker the test looks for at the end.
	lock := testenv.Quote(filepath.Join(g.dir, "gate.lock"))
	overlap := testenv.Quote(filepath.Join(g.dir, "overlap"))
	pre := func(barrier string) string {
		return "{ mkdir " + lock + " 2>/dev/null || touch " + overlap + "; }; " + g.hold(barrier) + "; rmdir " + lock + " 2>/dev/null"
	}
	parallel := "max_parallel = 2\nmax_parallel_gates = 1\nmax_in_flight = 2\n"
	p := crossRepoNew(t,
		schedScript(map[string]string{"g1/a": "a.txt", "g1/b": "b.txt"}),
		schedScript(map[string]string{"g2/a": "a.txt", "g2/b": "b.txt"}), parallel)
	crossRepoApprove(t, p, p.a, crossRepoPlanBody(t, "Goal of A",
		crossRepoTask{id: "a", file: "a.txt", pre: pre("hold")}, crossRepoTask{id: "b", file: "b.txt", pre: pre("hold")}))
	crossRepoApprove(t, p, p.b, crossRepoPlanBody(t, "Goal of B",
		crossRepoTask{id: "a", file: "a.txt", pre: pre("hold")}, crossRepoTask{id: "b", file: "b.txt", pre: pre("hold")}))
	ids := []string{"g1/a", "g1/b", "g2/a", "g2/b"}

	ra := crossRepoStart(t, p, p.a, g)
	rb := crossRepoStart(t, p, p.b, g)
	// One task of either repository holds the only gate slot; the other three, in both
	// repositories, wait for it.
	crossRepoWait(t, ra, rb, "one task in its gate and three waiting for the slot", func() bool {
		gated, waiting := 0, 0
		for _, id := range ids {
			switch st, ph := statusOf(t, p.s, id); {
			case st == store.TaskRunning && ph == store.PhaseGate:
				gated++
			case st == store.TaskRunning && ph == store.PhaseGateWait:
				waiting++
			}
		}
		return gated == 1 && waiting == 3
	})
	g.release(t, "hold")

	for _, c := range []struct {
		name string
		r    *asyncRun
	}{{"A", ra}, {"B", rb}} {
		if code := c.r.finish(t); code != ExitOK {
			t.Fatalf("run in %s: code %d\nstdout: %s\nstderr: %s", c.name, code, c.r.stdout, c.r.stderr)
		}
	}
	for _, id := range ids {
		if st, _ := statusOf(t, p.s, id); st != store.TaskVerified {
			t.Errorf("task %s = %s, want %s", id, st, store.TaskVerified)
		}
	}
	if _, err := os.Stat(filepath.Join(g.dir, "overlap")); err == nil {
		t.Errorf("two gates ran at once across the repositories")
	} else if !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
