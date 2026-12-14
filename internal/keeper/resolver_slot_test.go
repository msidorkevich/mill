package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

func TestPassRunsResolverOnlyWithAgentSlotAndReleasesItOnce(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q 'main task' shared.txt", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	g := &kslotGate{free: true}
	kslotInstall(e, g)
	e.moveMain(t, "shared.txt", mainSide)

	res := e.pass(t)
	if len(res.Rebased) != 1 || res.Rebased[0].ResolvedBy != ResolvedByAgent || len(res.Blocked) != 0 || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if e.roleCalls(runner.RoleResolver) != 1 {
		t.Fatalf("resolver calls = %d, want 1", e.roleCalls(runner.RoleResolver))
	}
	if len(g.asked) != 1 || g.asked[0] != taskID || g.before[0] != 0 {
		t.Fatalf("slots asked for %v with %v agent calls made before; want one for %s before any agent", g.asked, g.before, taskID)
	}
	if g.released != 1 {
		t.Fatalf("slot released %d times, want 1", g.released)
	}
}

func TestPassSkipsResolverWhenNoAgentSlot(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	g := &kslotGate{}
	kslotInstall(e, g)
	e.moveMain(t, "shared.txt", mainSide)
	ctx := context.Background()
	beforeTask, err := e.o.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	beforeBr, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}

	res := e.pass(t)
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none\n%s", n, e.out)
	}
	if !kslotSkippedForSlot(res) || len(res.Rebased) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v; want %s skipped for max_parallel\n%s", res, taskID, e.out)
	}
	tk, err := e.o.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != beforeTask.Status || tk.Reason != beforeTask.Reason {
		t.Fatalf("status = %s (%s), want %s (%s)", tk.Status, tk.Reason, beforeTask.Status, beforeTask.Reason)
	}
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA != beforeBr.HeadSHA || br.BaseSHA != beforeBr.BaseSHA || br.StartSHA != beforeBr.StartSHA ||
		git(t, e.wt, "rev-parse", "HEAD") != beforeBr.HeadSHA {
		t.Fatalf("branch = %+v, was %+v", br, beforeBr)
	}
	if by := e.restackedBy(t); len(by) != 0 {
		t.Fatalf("restacked events = %v, want none", by)
	}
}

func TestPassRunsFanInResolverOnlyWithAgentSlotAndReleasesItOnce(t *testing.T) {
	t.Parallel()
	f := remergeConflict(t, runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"fan.txt": "one\ntwo\nthree\nfour\nfive a b\n"})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	g := &kslotGate{free: true}
	kslotInstall(f.env, g)

	res := f.pass(t)
	if len(res.Rebased) != 1 || res.Rebased[0].ResolvedBy != ResolvedByAgent || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, f.out)
	}
	if len(g.asked) != 1 || g.asked[0] != fanInID || g.before[0] != 0 {
		t.Fatalf("slots asked for %v with %v agent calls made before; want one for %s before any agent", g.asked, g.before, fanInID)
	}
	if g.released != 1 {
		t.Fatalf("slot released %d times, want 1", g.released)
	}
}

func TestPassSkipsFanInResolverWhenNoAgentSlot(t *testing.T) {
	t.Parallel()
	f := remergeConflict(t, runner.Script{})
	g := &kslotGate{}
	kslotInstall(f.env, g)
	before, err := f.o.Store.GetTask(context.Background(), fanInID)
	if err != nil {
		t.Fatal(err)
	}

	res := f.pass(t)
	if n := len(f.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none\n%s", n, f.out)
	}
	skipped := false
	for _, sk := range res.Skipped {
		skipped = skipped || sk.TaskID == fanInID && strings.Contains(sk.Reason, "max_parallel")
	}
	if !skipped || len(res.Rebased) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v; want %s skipped for max_parallel\n%s", res, fanInID, f.out)
	}
	tk, err := f.o.Store.GetTask(context.Background(), fanInID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != before.Status || tk.Reason != before.Reason {
		t.Fatalf("status = %s (%s), want %s (%s)", tk.Status, tk.Reason, before.Status, before.Reason)
	}
	f.assertFanInUnchanged(t)
}

// kslotRestackBlocked blocks the task as a sync restack block after main moved into a
// conflict: the next pass's sync, not the keeper, retries the restack (syncer.Executor).
func kslotRestackBlocked(t *testing.T, e *env) {
	t.Helper()
	e.moveMain(t, "shared.txt", mainSide)
	if err := e.o.Store.BlockRestack(context.Background(), taskID, store.TaskVerified, "sync: restacking onto main conflicts in shared.txt"); err != nil {
		t.Fatal(err)
	}
}

func TestPassHandsAgentSlotToSyncResolverAndReleasesItOnce(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q 'main task' shared.txt", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	kslotRestackBlocked(t, e)
	g := &kslotGate{free: true}
	kslotInstall(e, g)

	res := e.pass(t)
	if len(res.Sync.Restacked) != 1 || len(res.Skipped) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if e.roleCalls(runner.RoleResolver) != 1 {
		t.Fatalf("resolver calls = %d, want 1\n%s", e.roleCalls(runner.RoleResolver), e.out)
	}
	if len(g.asked) != 1 || g.asked[0] != taskID || g.before[0] != 0 {
		t.Fatalf("slots asked for %v with %v agent calls made before; want one for %s before any agent", g.asked, g.before, taskID)
	}
	if g.released != 1 {
		t.Fatalf("slot released %d times, want 1", g.released)
	}
}

func TestPassSkipsSyncResolverWhenNoAgentSlot(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	kslotRestackBlocked(t, e)
	g := &kslotGate{}
	kslotInstall(e, g)
	ctx := context.Background()
	beforeTask, err := e.o.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	beforeBr, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}

	res := e.pass(t)
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none\n%s", n, e.out)
	}
	if len(g.asked) != 1 || g.asked[0] != taskID {
		t.Fatalf("slots asked for %v, want one for %s", g.asked, taskID)
	}
	if !kslotSkippedForSlot(res) || len(res.Sync.Restacked) != 0 || len(res.Sync.Blocked) != 0 {
		t.Fatalf("result = %+v; want %s skipped for max_parallel\n%s", res, taskID, e.out)
	}
	tk, err := e.o.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != beforeTask.Status || tk.Reason != beforeTask.Reason || tk.RestackBlockedFrom != beforeTask.RestackBlockedFrom {
		t.Fatalf("task = %s (%s), want %s (%s)", tk.Status, tk.Reason, beforeTask.Status, beforeTask.Reason)
	}
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if br.HeadSHA != beforeBr.HeadSHA || br.BaseSHA != beforeBr.BaseSHA || git(t, e.wt, "rev-parse", "HEAD") != beforeBr.HeadSHA {
		t.Fatalf("branch = %+v, was %+v", br, beforeBr)
	}
}
