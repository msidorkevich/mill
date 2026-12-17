package cistatus_test

import (
	"context"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

func (e *ciEnv) rcsWantStatus(taskID, want string) {
	e.t.Helper()
	task, err := e.s.GetTask(context.Background(), taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	if task.Status != want {
		e.t.Errorf("status of %s = %s, want %s", taskID, task.Status, want)
	}
}

// rcsRecord appends a ci-status event without setting the task's status, as an older mill did.
func (e *ciEnv) rcsRecord(taskID, sha, state string) {
	e.t.Helper()
	if _, err := e.s.AppendEvent(context.Background(), cistatus.Event, "g1", taskID,
		map[string]any{"sha": sha, "state": state, "url": "", "checks": []hook.StatusCheck{}}); err != nil {
		e.t.Fatal(err)
	}
}

// rcsApply runs ApplyRecorded, checks that no status hook ran, and returns the changed tasks.
func (e *ciEnv) rcsApply(goal string) []string {
	e.t.Helper()
	changed, err := cistatus.ApplyRecorded(context.Background(), e.s, goal)
	if err != nil {
		e.t.Fatal(err)
	}
	if b, err := os.ReadFile(e.calls); !os.IsNotExist(err) {
		e.t.Errorf("the status hook ran for %q (%v), want no run", b, err)
	}
	return changed
}

// rcsRepublish commits new work on taskID's branch, marks it gated and publishes it again.
func (e *ciEnv) rcsRepublish(taskID string) string {
	e.t.Helper()
	ctx := context.Background()
	br, err := e.s.GetBranch(ctx, taskID)
	if err != nil {
		e.t.Fatal(err)
	}
	br.HeadSHA = ciCommit(e.t, br.Worktree, "more.txt", "more work")
	br.GateSHA = br.HeadSHA
	if err := e.s.SaveBranch(ctx, br); err != nil {
		e.t.Fatal(err)
	}
	return e.ciPublish(taskID)
}

// rcsRefuseStatus makes the database refuse every status change of taskID.
func (e *ciEnv) rcsRefuseStatus(taskID string) {
	e.t.Helper()
	if _, err := e.s.DB().Exec(`CREATE TRIGGER rcs_refuse BEFORE UPDATE OF status ON tasks WHEN OLD.id = '` + taskID + `'
		BEGIN SELECT RAISE(ABORT, 'status refused'); END`); err != nil {
		e.t.Fatal(err)
	}
}

func TestPollSetsStatusFromFinalResultOfPublishedHead(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	e.ciPublish("g1/a")
	for _, step := range []struct{ state, want string }{
		{"pending", store.TaskPublished},
		{"success", store.TaskCIGreen},
		{"failure", store.TaskCIRed},
		{"pending", store.TaskCIRed},
		{"success", store.TaskCIGreen},
	} {
		e.ciScript("g1/a", step.state, "")
		e.advance(interval)
		if changes, _ := e.ciPoll(""); len(changes) != 1 || changes[0].State != step.state {
			t.Fatalf("changes = %+v, want one %s", changes, step.state)
		}
		e.rcsWantStatus("g1/a", step.want)
	}
}

func TestRepublishIsPublishedUntilPollSetsStatusForNewHead(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	old := e.ciPublish("g1/a")
	e.ciScript("g1/a", "failure", "")
	e.ciPoll("")
	e.rcsWantStatus("g1/a", store.TaskCIRed)

	if head := e.rcsRepublish("g1/a"); head == old {
		t.Fatalf("re-published the same head %s", head)
	}
	e.rcsWantStatus("g1/a", store.TaskPublished)
	e.ciScript("g1/a", "pending", "")
	e.ciPoll("")
	e.rcsWantStatus("g1/a", store.TaskPublished)
	e.ciScript("g1/a", "success", "")
	e.ciPoll("")
	e.rcsWantStatus("g1/a", store.TaskCIGreen)
}

func TestPollSetsStatusOfOtherTasksWhenOneCannotBeSet(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	e.ciPublish("g1/a")
	e.ciPublish("g1/b")
	e.ciScript("g1/a", "success", "")
	e.ciScript("g1/b", "success", "")
	e.rcsRefuseStatus("g1/a")

	changes, err := cistatus.Poll(context.Background(), cistatus.Options{
		Store: e.s, Cfg: e.cfg, Root: e.root, Out: &e.out, Stderr: &e.errOut, Now: e.clock,
	})
	var te *cistatus.TaskError
	if !errors.As(err, &te) || te.TaskID != "g1/a" || !strings.Contains(err.Error(), "status refused") {
		t.Errorf("err = %v, want a TaskError of g1/a with the cause", err)
	}
	// The result of a was recorded, so it is reported as a change too.
	if len(changes) != 2 || changes[0].TaskID != "g1/a" || changes[1].TaskID != "g1/b" {
		t.Errorf("changes = %+v, want g1/a and g1/b", changes)
	}
	e.rcsWantStatus("g1/a", store.TaskPublished)
	e.rcsWantStatus("g1/b", store.TaskCIGreen)
}

func TestRecordIfChangedSetsStatus(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	ctx := context.Background()
	old := e.ciPublish("g1/a")
	record := func(sha, state string) {
		t.Helper()
		if ok, err := cistatus.RecordIfChanged(ctx, e.s, "g1/a", sha, hook.Status{State: state}); err != nil || !ok {
			t.Fatalf("RecordIfChanged(%s) = %v, %v", state, ok, err)
		}
	}
	record(old, "pending")
	e.rcsWantStatus("g1/a", store.TaskPublished)
	record(old, "failure")
	e.rcsWantStatus("g1/a", store.TaskCIRed)
	record(old, "success")
	e.rcsWantStatus("g1/a", store.TaskCIGreen)

	// The task was published again while the hook was asked about the old head.
	head := e.rcsRepublish("g1/a")
	record(old, "failure")
	e.rcsWantStatus("g1/a", store.TaskPublished)

	e.rcsRefuseStatus("g1/a")
	ok, err := cistatus.RecordIfChanged(ctx, e.s, "g1/a", head, hook.Status{State: "success"})
	if !ok || err == nil || !strings.Contains(err.Error(), "g1/a") {
		t.Errorf("RecordIfChanged = %v, %v with a status that cannot be set, want true and an error naming g1/a", ok, err)
	}
}

func TestApplyRecordedUsesNewestFinalRecordOfPublishedHead(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	a, b := e.ciPublish("g1/a"), e.ciPublish("g1/b")
	e.ciPublish("g1/c")
	e.rcsRecord("g1/a", a, "failure")
	e.rcsRecord("g1/a", a, "success")
	e.rcsRecord("g1/a", a, "pending")
	e.rcsRecord("g1/b", b, "success")
	e.rcsRecord("g1/b", b, "failure")

	if got := e.rcsApply("g2"); len(got) != 0 {
		t.Errorf("changed %v for another goal, want none", got)
	}
	e.rcsWantStatus("g1/a", store.TaskPublished)
	if got, want := e.rcsApply("g1"), []string{"g1/a", "g1/b"}; !reflect.DeepEqual(got, want) {
		t.Errorf("changed = %v, want %v", got, want)
	}
	e.rcsWantStatus("g1/a", store.TaskCIGreen)
	e.rcsWantStatus("g1/b", store.TaskCIRed)
	e.rcsWantStatus("g1/c", store.TaskPublished)
	if got := e.rcsApply(""); len(got) != 0 {
		t.Errorf("a second call changed %v, want none", got)
	}
}

func TestApplyRecordedIgnoresRecordsOfOlderHeads(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	old := e.ciPublish("g1/a")
	e.rcsRecord("g1/a", old, "failure")
	head := e.rcsRepublish("g1/a")
	if got := e.rcsApply(""); len(got) != 0 {
		t.Errorf("changed %v from the record of an older head", got)
	}
	e.rcsWantStatus("g1/a", store.TaskPublished)

	// A late record of the older head does not hide the one of the published head.
	e.rcsRecord("g1/a", head, "success")
	e.rcsRecord("g1/a", old, "failure")
	e.rcsApply("")
	e.rcsWantStatus("g1/a", store.TaskCIGreen)
}

func TestApplyRecordedGoesOnAfterAFailingTask(t *testing.T) {
	t.Parallel()
	e := ciSetup(t)
	ctx := context.Background()
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		e.rcsRecord(id, e.ciPublish(id), "success")
	}
	if _, err := e.s.AppendEvent(ctx, cistatus.Event, "g1", "g1/a", "corrupt"); err != nil {
		t.Fatal(err)
	}
	e.rcsRefuseStatus("g1/b")

	changed, err := cistatus.ApplyRecorded(ctx, e.s, "")
	if want := []string{"g1/c"}; !reflect.DeepEqual(changed, want) {
		t.Errorf("changed = %v, want %v", changed, want)
	}
	e.rcsWantStatus("g1/c", store.TaskCIGreen)
	failed, rest := cistatus.ReportFailures(ctx, err, &e.errOut, nil)
	if want := []string{"g1/a", "g1/b"}; rest != nil || !reflect.DeepEqual(failed, want) {
		t.Errorf("failed tasks = %v, %v, want %v", failed, rest, want)
	}

	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := cistatus.ApplyRecorded(cancelled, e.s, ""); err == nil {
		t.Error("a cancelled call reported success")
	}
}
