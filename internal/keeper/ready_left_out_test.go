package keeper

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// unmovedChild adds a second goal whose task p landed and whose task x depends on p. x's verified
// branch, gated at its head, writes shared.txt on top of p's head, so the combined check leaves
// it out until it moves onto the base. It returns x's task id, its worktree and p's head.
func unmovedChild(t *testing.T, r *readyEnv) (string, string, string) {
	t.Helper()
	ctx := context.Background()
	spec := func(id string, deps []string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "change " + id,
			Acceptance: []string{id + " changed"}, Owns: []string{}, Size: "S", DependsOn: deps}
	}
	pl := plan.Plan{Goal: "other", Tasks: []taskspec.Spec{spec("p", []string{}), spec("x", []string{"p"})}}
	raw, _ := json.Marshal(pl)
	g, err := r.o.Store.CreateGoal(ctx, "other", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	p, x := store.TaskID(g.ID, "p"), store.TaskID(g.ID, "x")
	wt := filepath.Join(t.TempDir(), "x")
	name := "mill/" + x
	git(t, r.root, "worktree", "add", "-q", "-b", name, wt, r.base)
	pHead := writeCommit(t, wt, "p.txt", "parent\n", "work on p")
	head := writeCommit(t, wt, "shared.txt", "child side\n", "work on x")
	if err := r.o.Store.SaveBranch(ctx, store.Branch{TaskID: p, Name: "mill/" + p, Base: "main", BaseSHA: r.base, StartSHA: r.base,
		HeadSHA: pHead, GateSHA: pHead}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, p, store.TaskLanded)
	if err := r.o.Store.SaveBranch(ctx, store.Branch{TaskID: x, Name: name, Base: "main", BaseSHA: pHead, StartSHA: pHead,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, x, store.TaskVerified)
	return x, wt, pHead
}

func TestGreenDraftIgnoresUnmovedBranchOfOtherGoal(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	x, _, _ := unmovedChild(t, r)
	r.publishA(t, store.TaskCIGreen)
	recordCombined(t, r, "green", map[string]string{taskID: headOf(t, r, taskID)})
	hooks := r.readyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != taskID || r.markedReady(t, taskID) != 1 {
		t.Fatalf("hooks = %+v; want %s marked ready although it overlaps the left-out %s\n%s", hooks, taskID, x, r.out)
	}
	if out := r.out.String(); strings.Contains(out, "waits for a combined check") {
		t.Fatalf("output has a combined-check wait:\n%s", out)
	}
}

func TestMovedBranchOfOtherGoalHoldsOverlapAgain(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	x, wt, _ := unmovedChild(t, r)
	r.publishA(t, store.TaskCIGreen)
	// Move x onto the base: it is no longer left out.
	git(t, wt, "reset", "-q", "--hard", r.base)
	head := writeCommit(t, wt, "shared.txt", "child side, moved\n", "x moved")
	if err := r.o.Store.SaveBranch(context.Background(), store.Branch{TaskID: x, Name: "mill/" + x, Base: "main", BaseSHA: r.base,
		StartSHA: r.base, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	if hooks := r.readyPass(t); len(hooks) != 0 || r.markedReady(t, taskID) != 0 {
		t.Fatalf("hooks = %+v; want no ready event while no combined check covers the moved %s", hooks, x)
	}
	want := "waits for a combined check with " + x + " (both change shared.txt)"
	if out := r.out.String(); !strings.Contains(out, want) {
		t.Fatalf("output lacks %q:\n%s", want, out)
	}
	recordCombined(t, r, "green", map[string]string{taskID: headOf(t, r, taskID), x: head})
	hooks := r.readyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != taskID || r.markedReady(t, taskID) != 1 {
		t.Fatalf("hooks = %+v; want %s marked ready after a green combined check covers %s\n%s", hooks, taskID, x, r.out)
	}
}

func TestLeftOutCheckErrorFailsReadiness(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	x, wt, _ := unmovedChild(t, r)
	r.publishA(t, store.TaskCIGreen)
	recordCombined(t, r, "green", map[string]string{taskID: headOf(t, r, taskID)})
	// x claims to be moved onto main at an object that does not exist, so leaveOutUnmoved cannot
	// decide whether it was moved.
	head := headOf(t, r, x)
	if err := r.o.Store.SaveBranch(context.Background(), store.Branch{TaskID: x, Name: "mill/" + x, Base: "main",
		BaseSHA: strings.Repeat("f", 40), StartSHA: r.base, HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	k := &keeper{Options: r.o, upstream: "origin/main", res: &Result{}, recheck: &mergeRecheck{}}
	err := k.readyForReview(context.Background())
	reported := err != nil && strings.Contains(err.Error(), "decide which ready branches of other goals") ||
		strings.Contains(r.out.String(), "decide which ready branches of other goals")
	if !reported {
		t.Fatalf("readyForReview err = %v; want the failure to decide the left-out branches reported\n%s", err, r.out)
	}
	if len(k.res.ReadyHooks) != 0 || r.markedReady(t, taskID) != 0 {
		t.Fatalf("hooks = %+v; want %s never reported ready when the left-out check fails", k.res.ReadyHooks, taskID)
	}
}
