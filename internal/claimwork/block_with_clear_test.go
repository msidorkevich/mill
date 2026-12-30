package claimwork

import (
	"context"
	"errors"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestBlockWithClearBlocksTaskAndRecordsCondition(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a")
	storetest.SetStatus(t, s, "g1/a", store.TaskVerified)
	var blocked []string
	w := &Worker{Store: s, OnBlocked: func(id, reason string) { blocked = append(blocked, id+": "+reason) }}
	c := store.BlockClear{Kind: store.ClearCIGreen, Ref: "abc123"}
	if err := w.BlockWithClear(ctx, "g1/a", "CI failed", c); err != nil {
		t.Fatal(err)
	}
	tk, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.Reason != "CI failed" || tk.BlockClear == nil || *tk.BlockClear != c {
		t.Errorf("task = %+v (clear %+v), want blocked with %+v", tk, tk.BlockClear, c)
	}
	if len(blocked) != 1 || blocked[0] != "g1/a: CI failed" {
		t.Errorf("OnBlocked got %q, want the block reported once", blocked)
	}
}

func TestBlockWithClearLeavesLandedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a")
	storetest.SetStatus(t, s, "g1/a", store.TaskLanded)
	w := &Worker{Store: s, OnBlocked: func(id, _ string) { t.Errorf("OnBlocked called for %s", id) }}
	var gone *GoneError
	if err := w.BlockWithClear(ctx, "g1/a", "CI failed", store.BlockClear{Kind: store.ClearCIGreen, Ref: "abc"}); !errors.As(err, &gone) || gone.Status != store.TaskLanded {
		t.Errorf("BlockWithClear = %v, want a GoneError of a landed task", err)
	}
}

func TestBlockWithClearHostFailureDoesNotBlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, w := chfTask(t, store.TaskVerified)
	before, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	chfHostErr(t, w.BlockWithClear(ctx, "g1/a", chfHostReason, store.BlockClear{Kind: store.ClearCIGreen, Ref: "abc"}))
	chfUnchanged(t, s, before)
}
