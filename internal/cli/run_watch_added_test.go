package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestRunWatchStartsAddedTasksAndKeepsWatching(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {"g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `, "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `}}`
	root := goalRepo(t, script, "publish = \"auto\"\npublish_stacked = true\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	addRemote(t, root)
	s := openTestStore(t, root)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hung := runwHung(t) // only a hung watch gets this far
	waits, waitsAfterB := 0, 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			// The run only watches: g2/a is published. b depends on it.
			if r := run(t, root, nil, "goal", "add-task", "g2", "--file", addTaskCLIFile(t, "b", `["a"]`, `["b.txt"]`)); r.code != ExitOK {
				t.Fatalf("add-task: %+v", r)
			}
		}
		if st, _ := statusOf(t, s, "g2/b"); waits > 1 && st == store.TaskPublished {
			// Watching went on after b ran.
			if waitsAfterB++; waitsAfterB == 2 {
				cancel()
			}
		}
		if hung() {
			t.Error("the added task was not run")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, ctx, root, wait, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if st, _ := statusOf(t, s, "g2/b"); st != store.TaskPublished {
		t.Errorf("g2/b = %s, want published\n%s", st, r.stdout)
	}
	added := strings.Index(r.stdout, "Goal g2 has new tasks; running them.")
	if added < 0 {
		t.Fatalf("output does not say the new tasks run:\n%s", r.stdout)
	}
	if first := strings.Index(r.stdout, "Watching g2 until it lands"); first < 0 || first > added {
		t.Errorf("the added task did not run while the goal was watched:\n%s", r.stdout)
	}
	rest := r.stdout[added:]
	if !strings.Contains(rest, "Stopped watching g2") {
		t.Errorf("the run did not go on after the added task:\n%s", r.stdout)
	}
	if strings.Contains(rest, "Watching g2") {
		t.Errorf("the run announces again that it keeps g2, which it never stopped doing:\n%s", r.stdout)
	}
	if waitsAfterB != 2 {
		t.Errorf("keep waits after g2/b was published = %d, want 2", waitsAfterB)
	}
}
