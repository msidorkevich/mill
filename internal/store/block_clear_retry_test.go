package store

import (
	"context"
	"encoding/json"
	"testing"
)

// retryClearSet records c as what clears blocked task id.
func retryClearSet(t *testing.T, s *Store, id string, c BlockClear) {
	t.Helper()
	if err := s.SetBlockClear(context.Background(), id, c); err != nil {
		t.Fatal(err)
	}
}

func retryClearRun(t *testing.T, s *Store, id string, want BlockClear) bool {
	t.Helper()
	ok, err := s.RetryClearedBlock(context.Background(), id, want)
	if err != nil {
		t.Fatalf("RetryClearedBlock(%s): %v", id, err)
	}
	return ok
}

func TestRetryClearedBlockRetriesMatchingBlockToPending(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	holdsGoalTasks(t, s, []string{"a"}, nil)
	storeSeedStatus(t, s, "g/a", TaskBlocked)
	if err := s.SetGoalStatus(ctx, "g", GoalBlocked, "g/a blocked"); err != nil {
		t.Fatal(err)
	}
	c := BlockClear{Kind: ClearTaskLands, Ref: "g/b", Free: true}
	retryClearSet(t, s, "g/a", c)
	statusEvents := len(eventsOfKind(t, s, "g/a", "task-status"))

	if !retryClearRun(t, s, "g/a", c) {
		t.Fatal("RetryClearedBlock = false, want true")
	}
	got := spbTask(t, s, "g/a")
	if got.Status != TaskPending || got.Reason != "cleared: task-lands g/b" || got.BlockClear != nil {
		t.Fatalf("task = %+v, want pending with reason %q and no clear condition", got, "cleared: task-lands g/b")
	}
	evs := eventsOfKind(t, s, "g/a", "task-status")
	if len(evs) != statusEvents+1 || evs[len(evs)-1]["status"] != TaskPending ||
		evs[len(evs)-1]["reason"] != "cleared: task-lands g/b" {
		t.Fatalf("task-status events = %v, want one more for the retry", evs)
	}
	ops := operatorActionEvents(t, s)
	if len(ops) != 1 {
		t.Fatalf("operator-action events = %+v, want one auto retry", ops)
	}
	var op OperatorActionData
	if err := json.Unmarshal(ops[0].Data, &op); err != nil {
		t.Fatal(err)
	}
	if op.Action != OpRetry || op.Origin != OpOriginAuto || op.Task != "g/a" || op.Detail != "cleared: task-lands g/b" {
		t.Fatalf("operator action = %+v, want an auto retry of g/a", op)
	}
	g, err := s.GetGoal(ctx, "g")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != GoalApproved {
		t.Fatalf("goal status = %s, want approved", g.Status)
	}
}

func TestRetryClearedBlockRestoresPublishBlockedToVerified(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	spbApproved(t, s, "t")
	if err := s.BlockPublish(ctx, "t", 0, "publish failed"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "t", 3, "resolver"); err != nil {
		t.Fatal(err)
	}
	c := BlockClear{Kind: ClearReachable, Ref: "github.com"}
	retryClearSet(t, s, "t", c)

	if !retryClearRun(t, s, "t", c) {
		t.Fatal("RetryClearedBlock = false, want true")
	}
	got := spbTask(t, s, "t")
	if got.Status != TaskVerified || !got.Approved || got.ApprovedAttempt != 3 ||
		got.PublishBlocked != 0 || got.Reason != "cleared: reachable github.com" || got.BlockClear != nil {
		t.Fatalf("task = %+v, want verified and approved at attempt 3", got)
	}
	evs := eventsOfKind(t, s, "t", "task-status")
	if evs[len(evs)-1]["status"] != TaskVerified {
		t.Fatalf("last task-status event = %v, want verified", evs[len(evs)-1])
	}
}

func TestRetryClearedBlockKeepsApprovalOutsidePublishing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	spbApproved(t, s, "t")
	if err := s.BlockRestack(ctx, "t", TaskVerified, "conflict"); err != nil {
		t.Fatal(err)
	}
	before := spbTask(t, s, "t")
	if !before.Approved || before.ApprovedAttempt != 1 {
		t.Fatalf("setup: task = %+v, want approved at attempt 1", before)
	}
	var approvedAt string
	if err := s.db.QueryRowContext(ctx, `SELECT approved_at FROM tasks WHERE id = 't'`).Scan(&approvedAt); err != nil {
		t.Fatal(err)
	}
	c := BlockClear{Kind: ClearBaseMoved, Ref: "master"}
	retryClearSet(t, s, "t", c)

	if !retryClearRun(t, s, "t", c) {
		t.Fatal("RetryClearedBlock = false, want true")
	}
	got := spbTask(t, s, "t")
	if got.Status != TaskPending || !got.Approved || got.ApprovedAttempt != 1 {
		t.Fatalf("task = %+v, want pending, still approved at attempt 1", got)
	}
	var after string
	if err := s.db.QueryRowContext(ctx, `SELECT approved_at FROM tasks WHERE id = 't'`).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after != approvedAt {
		t.Fatalf("approved_at = %s, want %s", after, approvedAt)
	}
}

func TestRetryClearedBlockLeavesOtherBlocksUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	want := BlockClear{Kind: ClearTaskLands, Ref: "x"}
	cases := map[string]func(id string){
		"other kind": func(id string) {
			blockClearBlocked(t, s, id)
			retryClearSet(t, s, id, BlockClear{Kind: ClearGoalLands, Ref: "x"})
		},
		"other ref": func(id string) {
			blockClearBlocked(t, s, id)
			retryClearSet(t, s, id, BlockClear{Kind: ClearTaskLands, Ref: "y"})
		},
		"other free": func(id string) {
			blockClearBlocked(t, s, id)
			retryClearSet(t, s, id, BlockClear{Kind: ClearTaskLands, Ref: "x", Free: true})
		},
		"no condition": func(id string) {
			blockClearBlocked(t, s, id)
		},
		"not blocked": func(id string) {
			blockClearBlocked(t, s, id)
			retryClearSet(t, s, id, want)
			if err := s.SetTaskStatus(ctx, id, TaskPending, "", "retried by hand"); err != nil {
				t.Fatal(err)
			}
		},
	}
	for name, setup := range cases {
		setup(name)
		before := spbTask(t, s, name)
		events := len(eventsOfKind(t, s, name, "task-status"))
		ok, err := s.RetryClearedBlock(ctx, name, want)
		if err != nil || ok {
			t.Fatalf("%s: RetryClearedBlock = %v, %v; want false, nil", name, ok, err)
		}
		after := spbTask(t, s, name)
		if after.Status != before.Status || after.Reason != before.Reason ||
			(after.BlockClear == nil) != (before.BlockClear == nil) ||
			(after.BlockClear != nil && *after.BlockClear != *before.BlockClear) ||
			len(eventsOfKind(t, s, name, "task-status")) != events {
			t.Fatalf("%s changed: %+v, was %+v", name, after, before)
		}
	}
	if ops := operatorActionEvents(t, s); len(ops) != 0 {
		t.Fatalf("operator-action events = %+v, want none", ops)
	}
}
