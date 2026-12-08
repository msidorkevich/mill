package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// replayPlan is the fake planner's answer: a, and b stacked on a.
const replayPlan = `{
  "goal": "Replay",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write b.txt", "acceptance": ["b.txt exists"],
     "checks": ["test -f b.txt"], "owns": ["b.txt"], "depends_on": ["a"], "size": "S"}
  ]
}`

// replayTasks are the tasks of replayPlan once planned as g1.
var replayTasks = []string{"g1/a", "g1/b"}

// replayRepo makes an initialized repo on main with a temp bare origin and the fake runner
// scripted for the planner and the workers of replayPlan. It returns the root and the remote.
func replayRepo(t *testing.T) (root, bare string) {
	t.Helper()
	root = gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
max_parallel = 2
publish = "manual"
worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `{"planner": [{"output": ` + replayPlan + `}],
"tasks": {
  "g1/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `
}}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	return root, addRemote(t, root)
}

// replayGoalShow returns the goal status and the status of every task in `mill goal show --json`.
func replayGoalShow(t *testing.T, root, goal string) (string, map[string]string) {
	t.Helper()
	r := smeRun(t, root, "goal", "show", goal, "--json")
	var doc struct {
		Goal struct {
			Status string `json:"status"`
		} `json:"goal"`
		Tasks []struct {
			ID     string `json:"id"`
			Status string `json:"status"`
		} `json:"tasks"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("goal show --json: %v\n%s", err, r.stdout)
	}
	tasks := map[string]string{}
	for _, tk := range doc.Tasks {
		tasks[tk.ID] = tk.Status
	}
	return doc.Goal.Status, tasks
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestEventsStreamRebuildsGoalAndTaskStatuses(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare := replayRepo(t)

	// Plan with the fake planner, approve, run, publish, then land through the remote.
	smeRun(t, root, "plan", "write two files")
	smeRun(t, root, "plan", "approve", "g1")
	smeRun(t, root, "run", "g1")
	for _, id := range replayTasks {
		smeRun(t, root, "review", "approve", id)
	}
	f := forge(t, bare)
	smeMerge(t, f, "review/g1/a", "main")
	smeMerge(t, f, "review/g1/b", "main")
	smeRun(t, root, "sync")

	// Rebuild the statuses from the event stream alone. The stream is read once every task
	// has a landed event, polling with a deadline.
	var out string
	deadline := time.Now().Add(10 * time.Second)
	for {
		out = smeRun(t, root, "events", "--goal", "g1").stdout
		landed := map[string]bool{}
		for _, ev := range evcmdParse(t, out) {
			if k, ok := store.LookupEventKind(ev.Kind); ok && k.Status && k.Scope == "task" {
				var d struct {
					Status string `json:"status"`
				}
				if json.Unmarshal(ev.Data, &d) == nil && d.Status == store.TaskLanded {
					landed[ev.TaskID] = true
				}
			}
		}
		if len(landed) == len(replayTasks) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the event stream has no landed status for every task:\n%s", out)
		}
	}

	status := map[string]string{}
	seen := map[string]map[string]bool{}
	goalStatus := ""
	for _, ev := range evcmdParse(t, out) {
		k, ok := store.LookupEventKind(ev.Kind)
		if !ok {
			t.Errorf("event kind %q (seq %d) is not in the registry", ev.Kind, ev.Seq)
			continue
		}
		if !k.Status {
			continue
		}
		var d struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil || d.Status == "" {
			t.Errorf("status event %s (seq %d) has no data.status: %s (%v)", ev.Kind, ev.Seq, ev.Data, err)
			continue
		}
		switch k.Scope {
		case "task":
			if ev.GoalID == "" {
				t.Errorf("task status event %s (seq %d) of %s has no goal_id", ev.Kind, ev.Seq, ev.TaskID)
			}
			status[ev.TaskID] = d.Status
			if seen[ev.TaskID] == nil {
				seen[ev.TaskID] = map[string]bool{}
			}
			seen[ev.TaskID][d.Status] = true
		case "goal":
			goalStatus = d.Status
		}
	}

	wantGoal, wantTasks := replayGoalShow(t, root, "g1")
	if goalStatus == "" || goalStatus != wantGoal {
		t.Errorf("rebuilt goal status = %q, goal show says %q", goalStatus, wantGoal)
	}
	if len(wantTasks) != len(replayTasks) {
		t.Errorf("goal show lists %v, want the tasks %v", wantTasks, replayTasks)
	}
	if len(status) != len(wantTasks) {
		t.Errorf("rebuilt statuses of %v, goal show lists %v", status, wantTasks)
	}
	for id, want := range wantTasks {
		if got := status[id]; got != want {
			t.Errorf("rebuilt status of %s = %q, goal show says %q", id, got, want)
		}
	}
	for _, id := range replayTasks {
		if got := wantTasks[id]; got != store.TaskLanded {
			t.Errorf("%s = %q, want landed", id, got)
		}
		for _, st := range []string{store.TaskPending, store.TaskRunning, store.TaskVerified, store.TaskPublished, store.TaskLanded} {
			if !seen[id][st] {
				t.Errorf("the stream has no %s status event for %s (saw %v)", st, id, seen[id])
			}
		}
	}
}
