package claimwork

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// baseMovedCauseRefusal is a publish refusal by the own-paths rule, wrapped as a caller may.
func baseMovedCauseRefusal(t *testing.T) error {
	t.Helper()
	err := fmt.Errorf("publish: %w", &publish.RefusedError{
		Rule: "the published commit must change only the task's own paths", Msg: "base moved"})
	if !publish.BaseMovedRefusal(err) {
		t.Fatalf("BaseMovedRefusal(%v) = false; the rule name here is out of date", err)
	}
	return err
}

// baseMovedCauseOf is the publish block cause the store holds for task id.
func baseMovedCauseOf(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	tk, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || tk.PublishBlocked != 1 {
		t.Fatalf("task = %+v, want a publish block of attempt 1", tk)
	}
	return tk.PublishBlockCause
}

func TestBaseMovedCauseIsRecordedOnlyForAnOwnPathsRefusal(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a")
	storetest.SetStatus(t, s, "g1/a", store.TaskVerified)
	if err := s.ApproveTask(ctx, "g1/a", 1); err != nil {
		t.Fatal(err)
	}
	w := &Worker{Store: s}
	// The same blocked task each time, so each cause replaces the one before.
	for _, c := range []struct {
		name    string
		failure []error
		want    string
	}{
		{"own-paths refusal", []error{baseMovedCauseRefusal(t)}, store.PublishBlockBaseMoved},
		{"another error", []error{errors.New("push failed")}, ""},
		{"own-paths refusal again", []error{baseMovedCauseRefusal(t)}, store.PublishBlockBaseMoved},
		{"another refusal", []error{&publish.RefusedError{Rule: "dependency", Msg: "parent"}}, ""},
		{"no publish error", nil, ""},
	} {
		if err := w.BlockPublish(ctx, "g1/a", 1, c.name, c.failure...); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if got := baseMovedCauseOf(t, s, "g1/a"); got != c.want {
			t.Errorf("%s: PublishBlockCause = %q, want %q", c.name, got, c.want)
		}
	}
}
