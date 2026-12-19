package tui

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func TestFinishedGoalIsReadFromTheStoreOnce(t *testing.T) {
	t.Parallel()
	fx := frtSetup(t, 0, nil)
	landed, active := fx.ids[0], fx.ids[1]
	ctx := context.Background()
	if err := fx.st.SetGoalStatus(ctx, landed, store.GoalLanded, "landed"); err != nil {
		t.Fatal(err)
	}
	fx.frtTick(0)
	tasks := fx.m.snap.Tasks[landed]
	if len(tasks) != 2 {
		t.Fatalf("the first read shows %d tasks of the landed goal, want 2", len(tasks))
	}
	for i := range 3 {
		// A write to the active goal moves the token: every tick is a full read.
		if err := fx.st.SetTaskStatus(ctx, active+"/t1", store.TaskBlocked, "", "wait"); err != nil {
			t.Fatal(err)
		}
		if !fx.frtTick(time.Millisecond) {
			t.Fatalf("tick %d after a write did no full read", i+1)
		}
	}
	for _, read := range []string{"tasks", "deps", "stats", "usages"} {
		if n := fx.s.frtCount(read, landed); n != 1 {
			t.Errorf("%s of the landed goal read %d times over 4 full reads, want 1", read, n)
		}
		if n := fx.s.frtCount(read, active); n != 4 {
			t.Errorf("%s of the active goal read %d times over 4 full reads, want 4", read, n)
		}
	}
	if got := fx.m.snap.Tasks[landed]; len(got) != 2 || len(got[1].Deps) != 1 {
		t.Errorf("the landed goal's kept tasks = %+v, want t0 and t1 with its dep", got)
	}
	if _, ok := fx.m.snap.Spend[landed]; !ok {
		t.Error("the landed goal lost its spend")
	}
}

func TestFinishedGoalThatChangesIsReadAgain(t *testing.T) {
	t.Parallel()
	// The store's clock advances on every call, so every write moves the goal's task stamp.
	now := clock
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time {
		now = now.Add(time.Second)
		return now
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	fx := frtSetup(t, 0, st)
	goal := fx.ids[0]
	ctx := context.Background()
	if err := fx.st.SetGoalStatus(ctx, goal, store.GoalLanded, "landed"); err != nil {
		t.Fatal(err)
	}
	fx.frtTick(0)
	if err := fx.st.SetTaskStatus(ctx, goal+"/t1", store.TaskDropped, "", "late drop"); err != nil {
		t.Fatal(err)
	}
	fx.frtTick(time.Millisecond)
	for _, read := range []string{"tasks", "deps", "stats", "usages"} {
		if n := fx.s.frtCount(read, goal); n != 2 {
			t.Errorf("%s of the changed landed goal read %d times, want 2", read, n)
		}
	}
	for _, gt := range fx.m.snap.Tasks[goal] {
		if gt.ID == goal+"/t1" && gt.Status != store.TaskDropped {
			t.Errorf("t1 status = %q, want %q", gt.Status, store.TaskDropped)
		}
	}
}
