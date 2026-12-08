package keeper

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// ldpSetup is the stacked env (parent g1/a, child g1/c), both published, with main moved so
// that the parent conflicts with it: the pass restacks the parent with the resolver.
func ldpSetup(t *testing.T) *ksmEnv {
	t.Helper()
	e := ksmSetup(t)
	e.fake = runner.NewFake(runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	e.o.Pipeline.Runner = e.fake
	e.o.Claimer = store.NewClaimer("keep")
	e.ksmPublish(t, taskID)
	e.ksmPublish(t, ksmChild)
	e.moveMain(t, "shared.txt", mainSide)
	return e
}

// ldpLand lands task id as another step of the same pass does: under the pass's own claimer,
// releasing the claim once it is landed.
func ldpLand(ctx context.Context, s *store.Store, c store.Claimer, id string) error {
	if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
		return err
	}
	if err := s.SetTaskStatus(ctx, id, store.TaskLanded, "", ""); err != nil {
		return err
	}
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-landed", goalID, id, map[string]string{"method": "test"}); err != nil {
		return err
	}
	return s.ReleaseClaims(ctx, c, []string{id})
}

func ldpRestacked(t *testing.T, s *store.Store, id string) int {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, ev := range evs {
		if ev.Kind == "task-restacked" {
			n++
		}
	}
	return n
}

func ldpCheckChild(t *testing.T, e *ksmEnv, res Result) {
	t.Helper()
	for _, b := range res.Blocked {
		t.Errorf("blocked %s: %s", b.TaskID, b.Reason)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, ksmChild); tk.Status != store.TaskPublished && tk.Status != store.TaskVerified {
		t.Errorf("child is %s (%s), want published or verified\n%s", tk.Status, tk.Reason, e.out)
	}
	for _, bad := range []string{"cannot change status from landed", "claim is not held"} {
		if strings.Contains(e.out.String(), bad) {
			t.Errorf("output names %q:\n%s", bad, e.out)
		}
	}
}

// The parent lands after the pass listed its tasks and before its restack: the pass skips it
// and still keeps its child.
func TestKeepSkipsRestackOfTaskLandedDuringPass(t *testing.T) {
	t.Parallel()
	e := ldpSetup(t)
	ctx := context.Background()
	var fetches atomic.Int32
	var landErr error
	e.o.MergeRecheckInterval = -1
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		if fetches.Add(1) == 1 {
			landErr = ldpLand(ctx, e.o.Store, e.o.Claimer, taskID)
		}
		return gitx.Fetch(ctx, dir, remote)
	}

	res, err := Pass(ctx, e.o)
	if err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if landErr != nil || fetches.Load() == 0 {
		t.Fatalf("landing the parent during the pass: %v (fetches %d)", landErr, fetches.Load())
	}
	if n := ldpRestacked(t, e.o.Store, taskID); n != 0 {
		t.Errorf("task-restacked events of the landed parent = %d, want 0\n%s", n, e.out)
	}
	for _, r := range res.Rebased {
		if r.TaskID == taskID {
			t.Errorf("rebased the landed parent: %+v", r)
		}
	}
	if n := e.roleCalls(runner.RoleResolver); n != 0 {
		t.Errorf("resolver runs = %d, want none for the landed parent", n)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Errorf("parent is %s, want landed", tk.Status)
	}
	ldpCheckChild(t, e, res)
}

// ldpHost lands the parent when its gate starts after its restack, as a merge detected by
// another step of the pass does while the pass holds the parent's claim.
type ldpHost struct {
	host.Host
	wt, head string
	land     func() error
	once     sync.Once
	err      error
	landed   atomic.Bool
}

func (h *ldpHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	if spec.Dir == h.wt {
		if head, err := gitx.RevParse(ctx, h.wt, "HEAD"); err == nil && head != h.head {
			h.once.Do(func() {
				h.err = h.land()
				h.landed.Store(true)
			})
		}
	}
	return h.Host.Start(ctx, spec)
}

// The parent lands while its gate runs after the restack, and its claim is released: the pass
// neither fails on the claim nor blocks the parent or its child.
func TestKeepDoesNotBlockTaskOrChildLandedDuringPass(t *testing.T) {
	t.Parallel()
	e := ldpSetup(t)
	ctx := context.Background()
	h := &ldpHost{Host: e.o.Host, wt: e.wt, head: e.head,
		land: func() error { return ldpLand(context.Background(), e.o.Store, e.o.Claimer, taskID) }}
	e.o.Host = h

	res, err := Pass(ctx, e.o)
	if err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if !h.landed.Load() || h.err != nil {
		t.Fatalf("parent landed during its gate = %v (%v)\n%s", h.landed.Load(), h.err, e.out)
	}
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Errorf("parent is %s (%s), want landed", tk.Status, tk.Reason)
	}
	skipped := false
	for _, s := range res.Skipped {
		skipped = skipped || (s.TaskID == taskID && s.Reason == "landed during the pass")
	}
	if !skipped {
		t.Errorf("skipped = %+v, want %s landed during the pass\n%s", res.Skipped, taskID, e.out)
	}
	for _, r := range res.Republished {
		if r.TaskID == taskID {
			t.Errorf("re-published the landed parent: %+v", r)
		}
	}
	ldpCheckChild(t, e, res)
}
