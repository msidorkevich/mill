package keeper

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// ccgDefer leaves task id as a restack whose gate was deferred to CI does: gate_sha stays at
// an older commit (the base) than the head, published is the published commit and the task
// has status.
func ccgDefer(t *testing.T, o Options, id, published, status string) {
	t.Helper()
	ctx := context.Background()
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	br.GateSHA, br.PublishedSHA = br.BaseSHA, published
	br.PublishedRef = "review/" + id
	if err := o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, o.Store, id, status)
}

// ccgRebuilt returns a new commit on the base with the tree of rev, as publish builds one.
func ccgRebuilt(t *testing.T, root, rev string) string {
	t.Helper()
	return git(t, root, "commit-tree", rev+"^{tree}", "-p", "origin/main", "-m", "published")
}

// ccgSetup makes two ready tasks of different goals, without a dependency between them, and
// returns the environment and the two task ids.
func ccgSetup(t *testing.T) (*combinedEnv, string, string) {
	t.Helper()
	e := combinedSetup(t, "true", []string{"a"}, nil)
	r := &readyEnv{env: &env{o: e.o, root: e.root, base: git(t, e.root, "rev-parse", "origin/main")}}
	other, _ := otherGoalTask(t, r, "other.txt", "other\n")
	return e, e.ids[0], other
}

func TestCombinedCountsCIGatedBranches(t *testing.T) {
	t.Parallel()
	e, a, b := ccgSetup(t)
	for _, id := range []string{a, b} {
		head := headOf(t, &readyEnv{env: &env{o: e.o}}, id)
		ccgDefer(t, e.o, id, ccgRebuilt(t, e.root, head), store.TaskCIGreen)
	}
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	if !res.Ran || !res.Passed || !slices.Equal(res.Branches, []string{a, b}) {
		t.Fatalf("result = %+v; want a green check of %s and %s\n%s", res, a, b, e.out)
	}
}

func TestCombinedCountsCIGatedOnlyWhenGreenAtThePublishedTree(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status string
		sameTree     bool
	}{
		{"published tree differs from head", store.TaskCIGreen, false},
		{"CI pending", store.TaskPublished, true},
		{"CI red", store.TaskCIRed, true},
		{"verified", store.TaskVerified, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, a, b := ccgSetup(t)
			rev := "origin/main"
			if tc.sameTree {
				rev = headOf(t, &readyEnv{env: &env{o: e.o}}, a)
			}
			ccgDefer(t, e.o, a, ccgRebuilt(t, e.root, rev), tc.status)
			res, err := Combined(context.Background(), e.o)
			if err != nil {
				t.Fatalf("Combined: %v\n%s", err, e.out)
			}
			if res.Ran || !slices.Equal(res.Branches, []string{b}) {
				t.Fatalf("result = %+v; want only %s counted\n%s", res, b, e.out)
			}
		})
	}
}

func TestCombinedCountsCIGatedFailsOnUnreadablePublishedTree(t *testing.T) {
	t.Parallel()
	e, a, _ := ccgSetup(t)
	ccgDefer(t, e.o, a, strings.Repeat("0123456789", 4), store.TaskCIGreen)
	res, err := Combined(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), a) || !strings.Contains(err.Error(), "git fetch") {
		t.Fatalf("Combined = %+v, %v; want an error naming %s and what to do", res, err, a)
	}
}

func TestCombinedCountsCIGatedBranchesForTheDraftWait(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	// The same change as a's: the paths overlap and the two merge cleanly.
	other, _ := otherGoalTask(t, r, "shared.txt", taskSide)
	ccgDefer(t, r.o, other, ccgRebuilt(t, r.root, headOf(t, r, other)), store.TaskCIGreen)
	r.publishA(t, store.TaskCIGreen)
	if err := r.o.Store.SetBranchGate(context.Background(), taskID, r.base); err != nil {
		t.Fatal(err)
	}
	if hooks := r.readyPass(t); len(hooks) != 0 || r.markedReady(t, taskID) != 0 {
		t.Fatalf("hooks = %+v; want no ready event before a combined check covers %s with %s\n%s", hooks, taskID, other, r.out)
	}
	res, err := Combined(context.Background(), r.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, r.out)
	}
	if !res.Ran || !res.Passed || !slices.Equal(res.Branches, []string{taskID, other}) {
		t.Fatalf("result = %+v; want a green check of %s and %s\n%s", res, taskID, other, r.out)
	}
	hooks := r.readyPass(t)
	if len(hooks) != 1 || !hooks[0].OK || hooks[0].TaskID != taskID || r.markedReady(t, taskID) != 1 {
		t.Fatalf("hooks = %+v; want %s marked ready after the green combined check\n%s", hooks, taskID, r.out)
	}
}
