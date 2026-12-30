package cli

import (
	"bytes"
	"context"
	"sync"
	"testing"
	"time"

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

// cwrClock is a clock that moves one second forward on every reading.
type cwrClock struct {
	mu sync.Mutex
	t  time.Time
}

func cwrNewClock() *cwrClock {
	return &cwrClock{t: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)}
}

func (c *cwrClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

// cwrRun runs mill in root with the given keep wait and clock.
func cwrRun(t *testing.T, ctx context.Context, root string, wait func(context.Context, time.Duration) bool, now func() time.Time, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, Now: now, RunWatch: true}
	code := Run(ctx, env, args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// cwrWatches lists the keeper watches stored for root.
func cwrWatches(t *testing.T, root string) []store.KeeperWatch {
	t.Helper()
	ws, err := openTestStore(t, root).KeeperWatches(context.Background())
	if err != nil {
		t.Fatalf("KeeperWatches: %v", err)
	}
	return ws
}

// cwrGoalRecord returns the per-goal record of a `mill run <goal>` in root: of the two records
// stored, the second, after the run's own record made at its start.
func cwrGoalRecord(t *testing.T, root string) store.KeeperWatch {
	t.Helper()
	ws := cwrWatches(t, root)
	if len(ws) != 2 {
		t.Fatalf("keeper watches = %+v, want the run's record and its record of the goal", ws)
	}
	return ws[1]
}
