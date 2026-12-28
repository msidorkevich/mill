package claimwork

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

const chfHostReason = "git fetch origin: fatal: No user exists for uid 501"

// chfTask sets task g1/a of a temporary store to status and returns the store and a worker
// that fails the test when it reports a block.
func chfTask(t *testing.T, status string) (*store.Store, *Worker) {
	t.Helper()
	s := tempStore(t, "g1/a")
	storetest.SetStatus(t, s, "g1/a", status)
	w := &Worker{Store: s, OnBlocked: func(id, reason string) { t.Errorf("OnBlocked(%s, %q) called for a host failure", id, reason) }}
	return s, w
}

// chfUnchanged fails unless g1/a's status, reason and publish-block columns are those of before.
func chfUnchanged(t *testing.T, s *store.Store, before store.Task) {
	t.Helper()
	after, err := s.GetTask(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if after.Status != before.Status || after.Reason != before.Reason || after.PublishBlocked != before.PublishBlocked ||
		after.RestackBlockedFrom != before.RestackBlockedFrom || after.Approved != before.Approved {
		t.Errorf("task = %+v after a host failure, want it unchanged from %+v", after, before)
	}
}

// chfHostErr fails unless err is a host failure naming g1/a and the reason.
func chfHostErr(t *testing.T, err error) {
	t.Helper()
	if !errors.Is(err, host.ErrHost) {
		t.Fatalf("err = %v, want a host.ErrHost error", err)
	}
	want := "g1/a: not blocked: the host failed: " + chfHostReason + "; it is tried again once the host works"
	if err.Error() != want {
		t.Errorf("err = %q, want %q", err, want)
	}
}

func TestHostFailureReasonDoesNotBlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, w := chfTask(t, store.TaskVerified)
	before, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	chfHostErr(t, w.Block(ctx, "g1/a", chfHostReason))
	chfUnchanged(t, s, before)
}

func TestHostFailureDoesNotBlockPublish(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, w := chfTask(t, store.TaskVerified)
	if err := s.ApproveTask(ctx, "g1/a", 1); err != nil {
		t.Fatal(err)
	}
	before, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	chfHostErr(t, w.BlockPublish(ctx, "g1/a", 1, chfHostReason))
	chfUnchanged(t, s, before)

	// A failure marked as a host failure is one even when the reason does not say so.
	err = w.BlockPublish(ctx, "g1/a", 1, "push failed", host.ErrHost)
	if !errors.Is(err, host.ErrHost) || !strings.Contains(err.Error(), "g1/a") {
		t.Errorf("BlockPublish with a host failure = %v, want a host.ErrHost error naming g1/a", err)
	}
	chfUnchanged(t, s, before)
}

func TestHostFailureDoesNotBlockRestack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, w := chfTask(t, store.TaskPublished)
	before, err := s.GetTask(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	chfHostErr(t, w.BlockRestack(ctx, before, chfHostReason))
	chfUnchanged(t, s, before)
	chfHostErr(t, w.blockPreflight(ctx, before, chfHostReason))
	chfUnchanged(t, s, before)
}

func TestHostFailureCheckLetsOrdinaryReasonBlock(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := tempStore(t, "g1/a", "g1/b")
	storetest.SetStatus(t, s, "g1/a", store.TaskVerified)
	storetest.SetStatus(t, s, "g1/b", store.TaskPublished)
	w := &Worker{Store: s}
	if err := w.Block(ctx, "g1/a", "gate failed"); err != nil {
		t.Fatal(err)
	}
	b, err := s.GetTask(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if err := w.BlockRestack(ctx, b, "restack conflicted"); err != nil {
		t.Fatal(err)
	}
	for id, reason := range map[string]string{"g1/a": "gate failed", "g1/b": "restack conflicted"} {
		tk, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskBlocked || tk.Reason != reason {
			t.Errorf("%s = %s (%q), want blocked with %q", id, tk.Status, tk.Reason, reason)
		}
	}
}
