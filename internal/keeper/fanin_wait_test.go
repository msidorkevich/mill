package keeper

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// unmovedParentConflict is remergeConflict with the base branch moved on the remote by a
// commit that touches no task's files: a and b are left on the old base, so they have not
// moved onto their own new base yet. The keeper's clock is injected.
func unmovedParentConflict(t *testing.T, script runner.Script) *fanIn {
	t.Helper()
	f := remergeConflict(t, script)
	f.o.Now = func() time.Time { return time.Unix(1000, 0) }
	f.moveMain(t, "main.txt", "main moved\n")
	return f
}

func restackWait(t *testing.T, f *fanIn) store.Task {
	t.Helper()
	tk, err := f.o.Store.GetTask(context.Background(), fanInID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

func TestKeeperFanInRestackWaitWhileParentUnmovedLeavesTaskUnblocked(t *testing.T) {
	t.Parallel()
	f := unmovedParentConflict(t, runner.Script{runner.RoleResolver: {{Error: "agent crashed"}}})
	res := f.pass(t)
	if len(res.Blocked) != 0 || len(res.Rebased) != 0 || len(res.Waiting) != 1 || res.Waiting[0].TaskID != fanInID {
		t.Fatalf("result = %+v\n%s", res, f.out)
	}
	want := "waiting to restack: parent g2/a has not moved onto its new base yet (conflict at "
	if !strings.HasPrefix(res.Waiting[0].Reason, want) || !strings.Contains(res.Waiting[0].Reason, "fan.txt") {
		t.Fatalf("reason = %q, want it to start with %q and name fan.txt", res.Waiting[0].Reason, want)
	}
	tk := restackWait(t, f)
	if tk.Status != store.TaskVerified || tk.RestackWait != res.Waiting[0].Reason {
		t.Fatalf("task = status %s, restack wait %q", tk.Status, tk.RestackWait)
	}
	f.assertFanInUnchanged(t)
}

func TestKeeperFanInRestackWaitIsRetriedAndClearedOnSuccess(t *testing.T) {
	t.Parallel()
	f := unmovedParentConflict(t, runner.Script{
		runner.RoleResolver: {{Error: "agent crashed"}, resolverStep(map[string]string{"fan.txt": "one\ntwo\nthree\nfour\nfive a b\n"})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	if res := f.pass(t); len(res.Waiting) != 1 {
		t.Fatalf("first pass = %+v\n%s", res, f.out)
	}
	res := f.pass(t)
	if len(res.Rebased) != 1 || res.Rebased[0].TaskID != fanInID || len(res.Blocked) != 0 || len(res.Waiting) != 0 {
		t.Fatalf("second pass = %+v\n%s", res, f.out)
	}
	if tk := restackWait(t, f); tk.RestackWait != "" || tk.Status != store.TaskVerified {
		t.Fatalf("task = status %s, restack wait %q; want verified and no wait", tk.Status, tk.RestackWait)
	}
	if head := git(t, f.cWT, "rev-parse", "HEAD"); head == f.cHead || !f.isAncestor(t, f.aHead, head) {
		t.Fatalf("head %s is not restacked", head)
	}
}

func TestKeeperFanInRestackWaitRetriesWaitingTaskWhoseParentsDidNotMove(t *testing.T) {
	t.Parallel()
	f := setupFanIn(t, "test -f c.txt", runner.Script{})
	f.o.Now = func() time.Time { return time.Unix(1000, 0) }
	ctx := context.Background()
	if err := f.o.Store.SetRestackWait(ctx, fanInID, "waiting to restack: parent g2/a has not moved onto its new base yet (conflict at merging g2/a in fan.txt)"); err != nil {
		t.Fatal(err)
	}
	res := f.pass(t)
	if len(res.Rebased) != 1 || res.Rebased[0].TaskID != fanInID || len(res.Blocked) != 0 || len(res.Waiting) != 0 {
		t.Fatalf("result = %+v\n%s", res, f.out)
	}
	if tk := restackWait(t, f); tk.RestackWait != "" {
		t.Fatalf("restack wait = %q, want it cleared", tk.RestackWait)
	}
	if len(f.fake.Calls()) != 0 {
		t.Fatalf("agent calls = %d, want none", len(f.fake.Calls()))
	}
}

func TestKeeperFanInRestackWaitNotSetForConflictOnCurrentHeads(t *testing.T) {
	t.Parallel()
	f := remergeConflict(t, runner.Script{runner.RoleResolver: {{Error: "agent crashed"}}})
	f.o.Now = func() time.Time { return time.Unix(1000, 0) }
	res := f.pass(t)
	if len(res.Blocked) != 1 || res.Blocked[0].TaskID != fanInID || len(res.Waiting) != 0 {
		t.Fatalf("result = %+v\n%s", res, f.out)
	}
	if tk := restackWait(t, f); tk.Status != store.TaskBlocked || tk.RestackWait != "" {
		t.Fatalf("task = status %s, restack wait %q; want blocked and no wait", tk.Status, tk.RestackWait)
	}
	f.assertFanInUnchanged(t)
}
