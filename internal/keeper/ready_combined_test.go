package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// otherGoalTask adds a goal with one task whose verified branch, gated at its head, writes
// content to file from the base, and returns the task id and the branch's worktree.
func otherGoalTask(t *testing.T, r *readyEnv, file, content string) (string, string) {
	t.Helper()
	ctx := context.Background()
	pl := plan.Plan{Goal: "other", Tasks: []taskspec.Spec{{ID: "x", Title: "Task x", Kind: "implement", Spec: "change x",
		Acceptance: []string{"x changed"}, Owns: []string{}, Size: "S"}}}
	raw, _ := json.Marshal(pl)
	g, err := r.o.Store.CreateGoal(ctx, "other", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	id := store.TaskID(g.ID, "x")
	wt := filepath.Join(t.TempDir(), "x")
	name := "mill/" + id
	git(t, r.root, "worktree", "add", "-q", "-b", name, wt, r.base)
	if err := os.MkdirAll(filepath.Dir(filepath.Join(wt, file)), 0o755); err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, wt, file, content, "work on x")
	if err := r.o.Store.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: "main", BaseSHA: r.base, StartSHA: r.base,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, id, store.TaskVerified)
	return id, wt
}

// recordCombined records a combined check with result over heads on the remote base tip.
func recordCombined(t *testing.T, r *readyEnv, result string, heads map[string]string) {
	t.Helper()
	ctx := context.Background()
	base, err := gitx.RevParse(ctx, r.root, "refs/remotes/origin/main")
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{}
	for id := range heads {
		ids = append(ids, id)
	}
	if _, err := r.o.Store.AppendEvent(ctx, "combined-checked", "", "", map[string]any{
		"fingerprint": "fp-" + result, "base": base, "branches": ids, "heads": heads, "result": result}); err != nil {
		t.Fatal(err)
	}
}

func headOf(t *testing.T, r *readyEnv, id string) string {
	t.Helper()
	br, err := r.o.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br.HeadSHA
}

func TestReadyWaitsForCombinedCheckWithOverlappingGoal(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	other, _ := otherGoalTask(t, r, "shared.txt", "other side\n")
	r.publishA(t, store.TaskCIGreen)
	if hooks := r.readyPass(t); len(hooks) != 0 || r.markedReady(t, taskID) != 0 {
		t.Fatalf("hooks = %+v; want no ready event while no combined check covers %s with %s", hooks, taskID, other)
	}
	want := "waits for a combined check with " + other + " (both change shared.txt)"
	if out := r.out.String(); !strings.Contains(out, want) {
		t.Fatalf("output lacks %q:\n%s", want, out)
	}
	// The skip is logged once per published commit.
	r.readyPass(t)
	if n := strings.Count(r.out.String(), want); n != 1 {
		t.Fatalf("skip logged %d times, want 1:\n%s", n, r.out)
	}
}

func TestReadyAfterGreenCombinedCheckCoversBothHeads(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	other, _ := otherGoalTask(t, r, "shared.txt", "other side\n")
	r.publishA(t, store.TaskCIGreen)
	r.readyPass(t)
	recordCombined(t, r, "green", map[string]string{taskID: headOf(t, r, taskID), other: headOf(t, r, other)})
	hooks := r.readyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != taskID || r.markedReady(t, taskID) != 1 {
		t.Fatalf("hooks = %+v; want %s marked ready after a green combined check\n%s", hooks, taskID, r.out)
	}
}

func TestReadyStaysDraftAfterRedCombinedCheck(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	other, _ := otherGoalTask(t, r, "shared.txt", "other side\n")
	r.publishA(t, store.TaskCIGreen)
	recordCombined(t, r, "red", map[string]string{taskID: headOf(t, r, taskID), other: headOf(t, r, other)})
	if hooks := r.readyPass(t); len(hooks) != 0 || r.markedReady(t, taskID) != 0 {
		t.Fatalf("hooks = %+v; want no ready event after a red combined check", hooks)
	}
}

func TestReadyWaitsAgainWhenAHeadMovesAfterCombinedCheck(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	ctx := context.Background()
	other, wt := otherGoalTask(t, r, "shared.txt", "other side\n")
	r.publishA(t, store.TaskCIGreen)
	recordCombined(t, r, "green", map[string]string{taskID: headOf(t, r, taskID), other: headOf(t, r, other)})
	// The other goal's branch moves (and is gated again) after the check.
	moved := writeCommit(t, wt, "shared.txt", "other side, again\n", "more x")
	br, err := r.o.Store.GetBranch(ctx, other)
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA, br.GateSHA = moved, moved
	if err := r.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if hooks := r.readyPass(t); len(hooks) != 0 || r.markedReady(t, taskID) != 0 {
		t.Fatalf("hooks = %+v; want no ready event once %s moved after the combined check", hooks, other)
	}
	if want := "waits for a combined check with " + other; !strings.Contains(r.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, r.out)
	}
}

func TestReadyIgnoresOtherGoalWithoutOverlap(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	otherGoalTask(t, r, "sub/x.txt", "x\n")
	r.publishA(t, store.TaskCIGreen)
	if hooks := r.readyPass(t); len(hooks) != 1 || !hooks[0].OK || r.markedReady(t, taskID) != 1 {
		t.Fatalf("hooks = %+v; want %s marked ready, nothing of the other goal overlaps it\n%s", hooks, taskID, r.out)
	}
}

func TestReadyIgnoresOverlapWithinTheSameGoal(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	ctx := context.Background()
	// c, of a's goal, changes the same file and is ready.
	wt := filepath.Join(t.TempDir(), "c")
	name := "mill/" + readyChild
	git(t, r.root, "worktree", "add", "-q", "-b", name, wt, r.base)
	head := writeCommit(t, wt, "shared.txt", "c side\n", "work on c")
	if err := r.o.Store.SaveBranch(ctx, store.Branch{TaskID: readyChild, Name: name, Base: "main", BaseSHA: r.base, StartSHA: r.base,
		HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, readyChild, store.TaskVerified)
	r.publishA(t, store.TaskCIGreen)
	if hooks := r.readyPass(t); len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != taskID {
		t.Fatalf("hooks = %+v; want %s marked ready, its overlap is within its own goal\n%s", hooks, taskID, r.out)
	}
}
