package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// karRecord appends a ci-status event without setting the task's status, as an older mill did.
func karRecord(t *testing.T, e *env, id, sha, state string) {
	t.Helper()
	if _, err := e.o.Store.AppendEvent(context.Background(), cistatus.Event, "g1", id,
		map[string]any{"sha": sha, "state": state, "url": "", "checks": []hook.StatusCheck{}}); err != nil {
		t.Fatal(err)
	}
}

func karWantStatus(t *testing.T, e *env, id, want string) {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != want {
		t.Errorf("status of %s = %s, want %s\n%s", id, tk.Status, want, e.out)
	}
}

// karStatusEvents counts the task-status events of g1/a.
func karStatusEvents(t *testing.T, e *env) int {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == "task-status" {
			n++
		}
	}
	return n
}

func TestRecordedCIResultSetsStatusWithoutRunningTheHook(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		state, want string
		// final is the task's status after the pass, statuses how many statuses the pass set:
		// the green task is marked ready in the same pass.
		final    string
		statuses int
	}{
		{"success", store.TaskCIGreen, store.TaskMergeable, 2},
		{"failure", store.TaskCIRed, store.TaskCIRed, 1},
	} {
		t.Run(c.state, func(t *testing.T) {
			t.Parallel()
			e := ciFixSetup(t, "true", runner.Script{}, false)
			e.ciFixScript(t, c.state)
			karRecord(t, e.env, taskID, e.ciFixPublished(t), c.state)
			before := karStatusEvents(t, e.env)

			res := e.pass(t)
			karWantStatus(t, e.env, taskID, c.final)
			if q := e.ciFixQueried(t); len(q) != 0 || len(res.CI) != 0 {
				t.Errorf("hook ran for %v, CI changes = %+v; want the task not due", q, res.CI)
			}
			line := taskID + ": " + c.want + " (CI result recorded earlier)\n"
			if strings.Count(e.out.String(), line) != 1 {
				t.Errorf("output lacks one %q:\n%s", line, e.out)
			}
			if n := karStatusEvents(t, e.env); n != before+c.statuses {
				t.Errorf("task-status events = %d, want %d", n, before+c.statuses)
			}

			e.out.Reset()
			e.pass(t)
			karWantStatus(t, e.env, taskID, c.final)
			if n := karStatusEvents(t, e.env); n != before+c.statuses {
				t.Errorf("task-status events after a second pass = %d, want %d", n, before+c.statuses)
			}
			if strings.Contains(e.out.String(), "recorded earlier") {
				t.Errorf("a second pass reported a change:\n%s", e.out)
			}
		})
	}
}

func TestRecordedCIResultOfAnOlderHeadLeavesTheTaskPublished(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	kpsPublish(t, e, store.TaskPublished)
	karRecord(t, e, taskID, "0123456789012345678901234567890123456789", "success")

	e.pass(t)
	karWantStatus(t, e, taskID, store.TaskPublished)
}

func TestRecordedCIFailureToReadOneTaskIsReportedAndTheOthersAreSet(t *testing.T) {
	t.Parallel()
	for name, hooked := range map[string]bool{"no status hook": false, "status hook": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setupWith(t, "true", runner.Script{}, taskspec.Spec{ID: "b", Title: "Task b", Kind: "implement", Spec: "change c",
				Acceptance: []string{"c says task"}, Owns: []string{}, Size: "S"})
			head := kpsPublish(t, e, store.TaskPublished)
			karPublishSecond(t, e)
			if _, err := e.o.Store.AppendEvent(context.Background(), cistatus.Event, "g1", taskID, "corrupt"); err != nil {
				t.Fatal(err)
			}
			karRecord(t, e, "g1/b", head, "success")
			if hooked {
				e.o.Cfg.Status = "exit 4"
			}
			stderr := &strings.Builder{}
			e.o.Stderr = stderr
			e.o.Cfg.CIFix = true

			e.pass(t)
			karWantStatus(t, e, taskID, store.TaskPublished)
			karWantStatus(t, e, "g1/b", store.TaskCIGreen)
			if n := strings.Count(stderr.String(), "CI status query: corrupt "+cistatus.Event); n != 1 || !strings.Contains(stderr.String(), taskID) {
				t.Errorf("stderr reports %s %d times, want once:\n%s", taskID, n, stderr)
			}
		})
	}
}

// karPublishSecond records g1/b as published at g1/a's published head.
func karPublishSecond(t *testing.T, e *env) {
	t.Helper()
	ctx := context.Background()
	br := kpsBranch(t, e)
	br.TaskID, br.Name, br.Worktree = "g1/b", "mill/g1/b", t.TempDir()
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if _, err := e.o.Store.AppendEvent(ctx, "task-published", "g1", "g1/b", map[string]any{"sha": br.PublishedSHA}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.o.Store, "g1/b", store.TaskPublished)
}
