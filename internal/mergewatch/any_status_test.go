package mergewatch

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// anyStatusFixerRun puts published task id under a fixer run (running, return_status
// published), as a keeper's fixer leaves it when its process dies before recovery.
func anyStatusFixerRun(t *testing.T, o Options, id string) {
	t.Helper()
	if err := o.Store.StartRun(context.Background(), id, store.PhaseImplement, true); err != nil {
		t.Fatal(err)
	}
	if tk := anyStatusTask(t, o, id); tk.Status != store.TaskRunning || tk.ReturnStatus != store.TaskPublished {
		t.Fatalf("task %s = %s (return_status %q), want running back to published", id, tk.Status, tk.ReturnStatus)
	}
}

func anyStatusTask(t *testing.T, o Options, id string) store.Task {
	t.Helper()
	tk, err := o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// anyStatusUnpublished adds task id with a branch pushed to review/<id> but no recorded
// published commit, in status st.
func anyStatusUnpublished(t *testing.T, o Options, id, st string) {
	t.Helper()
	ctx := context.Background()
	root := o.Paths.Root
	spec := taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Size: "S"}
	if err := o.Store.CreateTask(ctx, spec); err != nil {
		t.Fatal(err)
	}
	base := git(t, root, "rev-parse", "main")
	wt := filepath.Join(t.TempDir(), "wt")
	name := "mill/t/" + id
	git(t, root, "worktree", "add", "-q", "-b", name, wt, base)
	head := writeCommit(t, wt, id+".txt", "work on "+id)
	git(t, root, "push", "-q", "origin", name+":refs/heads/review/"+id)
	if err := o.Store.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: "main", BaseSHA: base, StartSHA: base,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, o.Store, id, st)
}

func TestMergeCheckLandsRunningTaskWithoutLiveClaim(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t, "t")
	anyStatusFixerRun(t, o, "t")
	mergeOnForge(t, bare, "t")

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	want := Result{Landed: []Landed{{TaskID: "t", Method: syncer.MethodAncestor}}, Busy: []syncer.Busy{}, GoalsLanded: []string{}}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if tk := anyStatusTask(t, o, "t"); tk.Status != store.TaskLanded || tk.ReturnStatus != "" {
		t.Errorf("task = %s (return_status %q), want landed with return_status cleared", tk.Status, tk.ReturnStatus)
	}
}

func TestMergeCheckReportsRunningTaskWithLiveClaimBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare := fixture(t, "t")
	// The keeper claims the published task, then its fixer runs on it.
	fixer := store.NewClaimer("keep")
	if err := o.Store.ClaimTasks(ctx, fixer, []string{"t"}); err != nil {
		t.Fatal(err)
	}
	anyStatusFixerRun(t, o, "t")
	mergeOnForge(t, bare, "t")

	res, err := Check(ctx, o)
	if err != nil {
		t.Fatalf("check with a busy task failed: %v", err)
	}
	if len(res.Landed) != 0 || len(res.Busy) != 1 || res.Busy[0].TaskID != "t" {
		t.Errorf("result = %+v, want t busy and nothing landed", res)
	}
	if tk := anyStatusTask(t, o, "t"); tk.Status != store.TaskRunning || tk.ReturnStatus != store.TaskPublished {
		t.Errorf("task = %s (return_status %q), want it left running", tk.Status, tk.ReturnStatus)
	}
}

func TestMergeCheckLandsVerifiedAndPendingTasksWithPublishedCommit(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t, "verified", "pending", "open")
	storetest.SetStatus(t, o.Store, "verified", store.TaskVerified)
	storetest.SetStatus(t, o.Store, "pending", store.TaskPending)
	mergeOnForge(t, bare, "verified")
	mergeOnForge(t, bare, "pending")

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	want := []Landed{{TaskID: "pending", Method: syncer.MethodAncestor}, {TaskID: "verified", Method: syncer.MethodAncestor}}
	if !reflect.DeepEqual(res.Landed, want) || len(res.Busy) != 0 {
		t.Errorf("result = %+v, want %+v landed", res, want)
	}
	for id, st := range map[string]string{"verified": store.TaskLanded, "pending": store.TaskLanded, "open": store.TaskPublished} {
		if got := status(t, o, id); got != st {
			t.Errorf("%s status = %s, want %s", id, got, st)
		}
	}
}

func TestMergeCheckSkipsTasksWithoutPublishedCommit(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t)
	anyStatusUnpublished(t, o, "verified", store.TaskVerified)
	anyStatusUnpublished(t, o, "pending", store.TaskPending)
	anyStatusUnpublished(t, o, "running", store.TaskRunning)
	for _, id := range []string{"verified", "pending", "running"} {
		mergeOnForge(t, bare, id)
	}

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 || len(res.Busy) != 0 {
		t.Errorf("result = %+v, want nothing checked", res)
	}
	for _, id := range []string{"verified", "pending", "running"} {
		if got := status(t, o, id); got == store.TaskLanded {
			t.Errorf("%s landed without a published commit", id)
		}
	}
}

// anyStatusDeadPID is the pid of the keeper process that crashed in anyStatusCrashedFixer.
const anyStatusDeadPID = 999999

// anyStatusCrashedFixer leaves published task id as a keeper killed while its fixer ran
// leaves it: claimed by the dead keeper process, running back to published, with the fixer's
// attempt still running. The returned options use a store that judges that claim dead.
func anyStatusCrashedFixer(t *testing.T, o Options, id string) Options {
	t.Helper()
	ctx := context.Background()
	keeper := store.Claimer{Owner: "dead-keeper", PID: anyStatusDeadPID, Command: "run"}
	if err := o.Store.ClaimTasks(ctx, keeper, []string{id}); err != nil {
		t.Fatal(err)
	}
	anyStatusFixerRun(t, o, id)
	if _, err := o.Store.StartAttempt(ctx, id, 2, store.RoleImplementer); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, o.Paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) },
		ClaimAlive: func(c store.TaskClaim) (bool, error) { return c.PID != anyStatusDeadPID, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	o.Store = s
	return o
}

func TestMergeCheckLandsRunningTaskWhoseFixerCrashedMidAttempt(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare := fixture(t, "t")
	o = anyStatusCrashedFixer(t, o, "t")
	mergeOnForge(t, bare, "t")

	res, err := Check(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	want := Result{Landed: []Landed{{TaskID: "t", Method: syncer.MethodAncestor}}, Busy: []syncer.Busy{}, GoalsLanded: []string{}}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if tk := anyStatusTask(t, o, "t"); tk.Status != store.TaskLanded || tk.ReturnStatus != "" {
		t.Errorf("task = %s (return_status %q), want landed with return_status cleared", tk.Status, tk.ReturnStatus)
	}
	as, err := o.Store.Attempts(ctx, "t")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.Status == store.AttemptRunning {
			t.Errorf("attempt %d (%s) is still running after the task landed", a.N, a.Role)
		}
	}
	claims, err := o.Store.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := claims["t"]; ok {
		t.Errorf("claim on t = %+v left after landing, want none", c)
	}
}

func TestMergeCheckReportsRunningAttemptUnderLiveClaimBusy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare := fixture(t, "t")
	if err := o.Store.ClaimTasks(ctx, store.NewClaimer("keep"), []string{"t"}); err != nil {
		t.Fatal(err)
	}
	anyStatusFixerRun(t, o, "t")
	if _, err := o.Store.StartAttempt(ctx, "t", 2, store.RoleImplementer); err != nil {
		t.Fatal(err)
	}
	mergeOnForge(t, bare, "t")

	res, err := Check(ctx, o)
	if err != nil {
		t.Fatalf("check with a busy task failed: %v", err)
	}
	if len(res.Landed) != 0 || len(res.Busy) != 1 || res.Busy[0].TaskID != "t" {
		t.Errorf("result = %+v, want t busy and nothing landed", res)
	}
	if got := status(t, o, "t"); got != store.TaskRunning {
		t.Errorf("t status = %s, want it left running", got)
	}
}
