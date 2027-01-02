package keeper

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

const readyChild = "g1/c"

// readyEnv is a goal with task a (no dependency) and task c (depends on a), with a fake status
// hook that appends a line per ready event to records and exits 3 while fail exists.
type readyEnv struct {
	*env
	records, fail string
}

func readySetup(t *testing.T) *readyEnv {
	t.Helper()
	child := taskspec.Spec{ID: "c", Title: "Task c", Kind: "implement", Spec: "add c",
		Acceptance: []string{"c exists"}, Owns: []string{}, Size: "S", DependsOn: []string{"a"}}
	e := setupWith(t, "true", runner.Script{}, child)
	dir := t.TempDir()
	r := &readyEnv{env: e, records: filepath.Join(dir, "ready"), fail: filepath.Join(dir, "fail")}
	e.o.Cfg.HookTimeout = config.Duration{Duration: commandTimeout}
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"ready"'*) echo ready >> '` + r.records + `'; ` +
		`if [ -f '` + r.fail + `' ]; then echo "forge refused"; exit 3; fi; exit 0;; *) exit 64;; esac`
	e.o.Claimer = store.NewClaimer("keep")
	return r
}

// publishA publishes task a onto main and gives it status.
func (r *readyEnv) publishA(t *testing.T, status string) {
	t.Helper()
	if _, err := publish.Publish(context.Background(), publish.Options{Store: r.o.Store, Cfg: r.o.Cfg, Paths: r.o.Paths, Host: r.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, taskID, status)
}

// readyPass runs the ready step of one pass and returns its result.
func (r *readyEnv) readyPass(t *testing.T) []ReadyHook {
	t.Helper()
	k := &keeper{Options: r.o, upstream: "origin/main", res: &Result{}, recheck: &mergeRecheck{}}
	if err := k.readyForReview(context.Background()); err != nil {
		t.Fatalf("readyForReview: %v\n%s", err, r.out)
	}
	return k.res.ReadyHooks
}

func (r *readyEnv) sent(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(r.records)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(b)))
}

func (r *readyEnv) markedReady(t *testing.T, id string) int {
	t.Helper()
	evs, err := r.o.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == MarkedReadyEvent {
			n++
		}
	}
	return n
}

func TestReadyForReviewSendsReadyOnceForGreenRepublishedTask(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	head := kpsBranch(t, r.env).PublishedSHA
	hooks := r.readyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != taskID || hooks[0].HeadSHA != head {
		t.Fatalf("hooks = %+v, want one successful ready event at %s", hooks, head)
	}
	if n := r.sent(t); n != 1 {
		t.Fatalf("%d ready events, want 1", n)
	}
	if n := r.markedReady(t, taskID); n != 1 {
		t.Fatalf("%d marked-ready events, want 1", n)
	}
	if hooks := r.readyPass(t); len(hooks) != 0 || r.sent(t) != 1 || r.markedReady(t, taskID) != 1 {
		t.Fatalf("second pass: hooks = %+v, %d sent; want nothing sent again", hooks, r.sent(t))
	}
}

func TestReadyForReviewSkipsPendingAndRedCI(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskPublished, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			r := readySetup(t)
			r.publishA(t, status)
			if hooks := r.readyPass(t); len(hooks) != 0 || r.sent(t) != 0 || r.markedReady(t, taskID) != 0 {
				t.Fatalf("hooks = %+v, %d sent; want no ready event while %s", hooks, r.sent(t), status)
			}
		})
	}
}

func TestReadyForReviewWaitsForEveryDependencyToLand(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	ctx := context.Background()
	r.publishA(t, store.TaskCIGreen)
	// c is published onto a's review branch, as a stacked task is, with a's still open.
	head := kpsBranch(t, r.env).PublishedSHA
	cb := store.Branch{TaskID: readyChild, Name: "mill/" + readyChild, Base: "mill/" + taskID, BaseSHA: head, HeadSHA: head, PublishedRef: "review/c", PublishedSHA: head}
	if err := r.o.Store.SaveBranch(ctx, cb); err != nil {
		t.Fatal(err)
	}
	if err := r.o.Store.RecordTaskPublished(ctx, "g1", readyChild, store.TaskPublishedData{SHA: head, Onto: "main"}); err != nil {
		t.Fatal(err)
	}
	if _, err := r.o.Store.AppendEvent(ctx, "task-verdict", "g1", readyChild, map[string]any{"attempt": 1, "head": head,
		"verdict": map[string]any{"verdict": "pass", "summary": "fine", "findings": []any{}}}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, readyChild, store.TaskCIGreen)
	hooks := r.readyPass(t)
	if len(hooks) != 1 || hooks[0].TaskID != taskID {
		t.Fatalf("hooks = %+v, want only %s marked ready while it is unlanded for %s", hooks, taskID, readyChild)
	}
	if r.markedReady(t, readyChild) != 0 {
		t.Fatalf("%s was marked ready with an unlanded dependency", readyChild)
	}
	storetest.SetStatus(t, r.o.Store, taskID, store.TaskLanded)
	hooks = r.readyPass(t)
	if len(hooks) != 1 || hooks[0].TaskID != readyChild || !hooks[0].OK {
		t.Fatalf("hooks = %+v, want %s marked ready once its dependency landed", hooks, readyChild)
	}
}

func TestReadyForReviewRetriesFailingHookNextPass(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	if err := os.WriteFile(r.fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	hooks := r.readyPass(t)
	if len(hooks) != 1 || hooks[0].OK || !strings.Contains(hooks[0].Reason, "forge refused") {
		t.Fatalf("hooks = %+v, want one failed ready event naming the hook output", hooks)
	}
	if !strings.Contains(r.out.String(), "sent again in the next pass") {
		t.Errorf("failure not reported:\n%s", r.out)
	}
	if r.markedReady(t, taskID) != 0 {
		t.Fatal("a failed hook recorded marked-ready")
	}
	if err := os.Remove(r.fail); err != nil {
		t.Fatal(err)
	}
	hooks = r.readyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || r.markedReady(t, taskID) != 1 || r.sent(t) != 2 {
		t.Fatalf("retry: hooks = %+v, %d sent; want a successful second event", hooks, r.sent(t))
	}
}

func TestCIPassMarksGreenPRReadyDuringCombinedCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "success")
	pub := e.ciFixPublished(t)
	// A combined check of another process holds the task's claim.
	holder := store.NewClaimer("run-sync")
	if err := e.o.Store.ClaimTasks(ctx, holder, []string{taskID}); err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.SetClaimActivity(ctx, holder, taskID, "run-sync: combined check"); err != nil {
		t.Fatal(err)
	}

	res := e.ciPass(t)
	if n := ciPassMarkedReady(t, e, pub); n != 1 || len(res.ReadyHooks) != 1 || !res.ReadyHooks[0].OK || len(res.Busy) != 0 {
		t.Fatalf("%d marked-ready events, hooks %+v, busy %+v; want it marked ready once during the combined check\n%s",
			n, res.ReadyHooks, res.Busy, e.out)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskMergeable {
		t.Fatalf("status = %s, want mergeable\n%s", tk.Status, e.out)
	}
	claims, err := e.o.Store.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := claims[taskID]; !ok || c.Owner != holder.Owner || c.Activity != "run-sync: combined check" {
		t.Fatalf("claim on %s = %+v (held %v); want the combined check's claim left as it was", taskID, c, ok)
	}

	// The next CI pass sends nothing more for the same commit.
	e.now = e.now.Add(ciFixInterval)
	res = e.ciPass(t)
	if n := ciPassMarkedReady(t, e, pub); n != 1 || len(res.ReadyHooks) != 0 {
		t.Fatalf("%d marked-ready events, hooks %+v; want no second ready event\n%s", n, res.ReadyHooks, e.out)
	}
}
