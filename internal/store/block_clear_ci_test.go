package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
)

// ciGreenPublished makes existing task id approved at attempt 1 and published as review ref
// "mill/<id>" at sha.
func ciGreenPublished(t *testing.T, s *Store, id, sha string) {
	t.Helper()
	ctx := context.Background()
	storeSeedStatus(t, s, id, TaskVerified)
	approve(t, s, id, 1)
	if err := s.SaveBranch(ctx, Branch{TaskID: id, Name: "mill/" + id, Base: "master", HeadSHA: sha}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBranchPublished(ctx, id, "mill/"+id, sha); err != nil {
		t.Fatal(err)
	}
	storeSeedStatus(t, s, id, TaskPublished)
}

func ciGreenBranch(t *testing.T, s *Store, id string) Branch {
	t.Helper()
	b, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func ciGreenApproval(t *testing.T, s *Store, id string) (string, int) {
	t.Helper()
	task := spbTask(t, s, id)
	if !task.Approved {
		t.Fatalf("task %s = %+v, want approved", id, task)
	}
	return task.ApprovedAt, task.ApprovedAttempt
}

func TestBlockWithClearCIGreenKeepsPublishedStateAndApproval(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	if err := s.CreateTask(ctx, spec("t")); err != nil {
		t.Fatal(err)
	}
	ciGreenPublished(t, s, "t", "abc123")
	at, attempt := ciGreenApproval(t, s, "t")
	branch := ciGreenBranch(t, s, "t")
	events := len(eventsOfKind(t, s, "t", "task-status"))

	c := BlockClear{Kind: ClearCIGreen, Ref: "abc123", Free: true}
	if err := s.BlockWithClear(ctx, "t", "CI failed again on abc123", c); err != nil {
		t.Fatal(err)
	}
	got := spbTask(t, s, "t")
	if got.Status != TaskBlocked || got.Reason != "CI failed again on abc123" {
		t.Fatalf("task = %+v, want blocked with the reason", got)
	}
	if got.BlockClear == nil || *got.BlockClear != c {
		t.Fatalf("BlockClear = %+v, want %+v", got.BlockClear, c)
	}
	if gotAt, gotAttempt := ciGreenApproval(t, s, "t"); gotAt != at || gotAttempt != attempt {
		t.Fatalf("approval = %s at %d, want %s at %d", gotAt, gotAttempt, at, attempt)
	}
	after := ciGreenBranch(t, s, "t")
	if after.PublishedRef != "mill/t" || after.PublishedSHA != "abc123" || after.PublishedRef != branch.PublishedRef {
		t.Fatalf("branch = %+v, want published as mill/t at abc123", after)
	}
	evs := eventsOfKind(t, s, "t", "task-status")
	if len(evs) != events+1 || evs[len(evs)-1]["status"] != TaskBlocked ||
		evs[len(evs)-1]["reason"] != "CI failed again on abc123" {
		t.Fatalf("task-status events = %v, want one more for the block", evs)
	}
}

func TestBlockedUntilCIGreenListsOnlyCIGreenBlocksOfRepo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := repoColOpen(t, path, repoColA)
	b := repoColOpen(t, path, repoColB)

	for _, id := range []string{"ci2", "ci1", "other", "none", "left"} {
		blockClearBlocked(t, a, id)
	}
	blockClearBlocked(t, b, "elsewhere")
	for id, c := range map[string]BlockClear{
		"ci2":   {Kind: ClearCIGreen, Ref: "s2"},
		"ci1":   {Kind: ClearCIGreen, Ref: "s1"},
		"other": {Kind: ClearBaseMoved, Ref: "master"},
		"left":  {Kind: ClearCIGreen, Ref: "s3"},
	} {
		if err := a.SetBlockClear(ctx, id, c); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.SetBlockClear(ctx, "elsewhere", BlockClear{Kind: ClearCIGreen, Ref: "s4"}); err != nil {
		t.Fatal(err)
	}
	storeSeedStatus(t, a, "left", TaskPending)

	got, err := a.BlockedUntilCIGreen(ctx, repoColA.Root)
	if err != nil {
		t.Fatal(err)
	}
	if ids := blockClearIDs(got); !reflect.DeepEqual(ids, []string{"ci1", "ci2"}) {
		t.Fatalf("BlockedUntilCIGreen(%s) = %v, want [ci1 ci2]", repoColA.Root, ids)
	}
	if got[0].BlockClear == nil || got[0].BlockClear.Ref != "s1" {
		t.Errorf("ci1: BlockClear = %+v, want ref s1", got[0].BlockClear)
	}
	got, err = b.BlockedUntilCIGreen(ctx, repoColB.Root)
	if err != nil {
		t.Fatal(err)
	}
	if ids := blockClearIDs(got); !reflect.DeepEqual(ids, []string{"elsewhere"}) {
		t.Fatalf("BlockedUntilCIGreen(%s) = %v, want [elsewhere]", repoColB.Root, ids)
	}
}

func TestRetryClearedBlockCIGreenMovesTaskToCIGreen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	// g/b stays pending, so the unblocked goal is approved again rather than done.
	holdsGoalTasks(t, s, []string{"a", "b"}, nil)
	ciGreenPublished(t, s, "g/a", "abc123")
	c := BlockClear{Kind: ClearCIGreen, Ref: "abc123"}
	if err := s.BlockWithClear(ctx, "g/a", "CI failed again", c); err != nil {
		t.Fatal(err)
	}
	if err := s.SetGoalStatus(ctx, "g", GoalBlocked, "g/a blocked"); err != nil {
		t.Fatal(err)
	}
	at, attempt := ciGreenApproval(t, s, "g/a")
	events := len(eventsOfKind(t, s, "g/a", "task-status"))

	if !retryClearRun(t, s, "g/a", c) {
		t.Fatal("RetryClearedBlock = false, want true")
	}
	got := spbTask(t, s, "g/a")
	if got.Status != TaskCIGreen || got.Reason != "cleared: ci-green abc123" || got.BlockClear != nil {
		t.Fatalf("task = %+v, want ci-green with reason %q and no clear condition", got, "cleared: ci-green abc123")
	}
	if gotAt, gotAttempt := ciGreenApproval(t, s, "g/a"); gotAt != at || gotAttempt != attempt {
		t.Fatalf("approval = %s at %d, want %s at %d", gotAt, gotAttempt, at, attempt)
	}
	if b := ciGreenBranch(t, s, "g/a"); b.PublishedRef != "mill/g/a" || b.PublishedSHA != "abc123" {
		t.Fatalf("branch = %+v, want still published as mill/g/a at abc123", b)
	}
	evs := eventsOfKind(t, s, "g/a", "task-status")
	if len(evs) != events+1 || evs[len(evs)-1]["status"] != TaskCIGreen ||
		evs[len(evs)-1]["reason"] != "cleared: ci-green abc123" {
		t.Fatalf("task-status events = %v, want one more for the clear", evs)
	}
	ops := operatorActionEvents(t, s)
	if len(ops) != 1 {
		t.Fatalf("operator-action events = %+v, want one auto retry", ops)
	}
	g, err := s.GetGoal(ctx, "g")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != GoalApproved {
		t.Fatalf("goal status = %s, want approved", g.Status)
	}
}

func TestRetryClearedBlockCIGreenLeavesStaleOrReplacedBlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	want := BlockClear{Kind: ClearCIGreen, Ref: "abc123"}
	cases := map[string]func(id string){
		"republished": func(id string) {
			ciGreenPublished(t, s, id, "abc123")
			if err := s.BlockWithClear(ctx, id, "CI failed again", want); err != nil {
				t.Fatal(err)
			}
			if err := s.SetBranchPublished(ctx, id, "mill/"+id, "def456"); err != nil {
				t.Fatal(err)
			}
		},
		"unpublished": func(id string) {
			ciGreenPublished(t, s, id, "abc123")
			if err := s.BlockWithClear(ctx, id, "CI failed again", want); err != nil {
				t.Fatal(err)
			}
			if err := s.UnpublishBranch(ctx, id); err != nil {
				t.Fatal(err)
			}
		},
		"replaced": func(id string) {
			ciGreenPublished(t, s, id, "abc123")
			if err := s.BlockWithClear(ctx, id, "CI failed again", want); err != nil {
				t.Fatal(err)
			}
			retryClearSet(t, s, id, BlockClear{Kind: ClearOperator})
		},
	}
	for name, setup := range cases {
		if err := s.CreateTask(ctx, spec(name)); err != nil {
			t.Fatal(err)
		}
		setup(name)
		before := spbTask(t, s, name)
		events := len(eventsOfKind(t, s, name, "task-status"))
		ok, err := s.RetryClearedBlock(ctx, name, want)
		if err != nil || ok {
			t.Fatalf("%s: RetryClearedBlock = %v, %v; want false, nil", name, ok, err)
		}
		after := spbTask(t, s, name)
		if !reflect.DeepEqual(after, before) || len(eventsOfKind(t, s, name, "task-status")) != events {
			t.Fatalf("%s changed:\nafter  %+v\nbefore %+v", name, after, before)
		}
	}
	if ops := operatorActionEvents(t, s); len(ops) != 0 {
		t.Fatalf("operator-action events = %+v, want none", ops)
	}
}
