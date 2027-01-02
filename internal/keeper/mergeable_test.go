package keeper

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// kmgWantStatus fails unless task id has status.
func kmgWantStatus(t *testing.T, r *readyEnv, id, status string) {
	t.Helper()
	tk, err := r.o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != status {
		t.Fatalf("%s = %s %q, want %s\n%s", id, tk.Status, tk.Reason, status, r.out)
	}
}

// kmgMarkedAt fails unless g1/a has exactly one marked-ready event, for its published commit.
func kmgMarkedAt(t *testing.T, r *readyEnv) {
	t.Helper()
	head := kpsBranch(t, r.env).PublishedSHA
	if evs := fixNothingEvents(t, &ciFixEnv{env: r.env}, MarkedReadyEvent); len(evs) != 1 || evs[0]["head"] != head {
		t.Fatalf("marked-ready events = %v, want one at %s\n%s", evs, head, r.out)
	}
}

// kmgEvents counts the events of the store.
func kmgEvents(t *testing.T, r *readyEnv) int {
	t.Helper()
	evs, err := r.o.Store.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	return len(evs)
}

// kmgRecordMarked records that g1/a was marked ready at its published commit, as a mill that
// did not know the mergeable status did.
func kmgRecordMarked(t *testing.T, r *readyEnv) {
	t.Helper()
	if _, err := r.o.Store.AppendEvent(context.Background(), MarkedReadyEvent, "g1", taskID,
		map[string]string{"head": kpsBranch(t, r.env).PublishedSHA}); err != nil {
		t.Fatal(err)
	}
}

func TestMergeableAfterThePRIsMarkedReady(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	if hooks := r.readyPass(t); len(hooks) != 1 || !hooks[0].OK {
		t.Fatalf("hooks = %+v, want one successful ready event\n%s", hooks, r.out)
	}
	kmgWantStatus(t, r, taskID, store.TaskMergeable)
	kmgMarkedAt(t, r)

	before, br := kmgEvents(t, r), kpsBranch(t, r.env)
	if hooks := r.readyPass(t); len(hooks) != 0 || r.sent(t) != 1 {
		t.Fatalf("second pass: hooks = %+v, %d sent; want nothing sent again", hooks, r.sent(t))
	}
	kmgWantStatus(t, r, taskID, store.TaskMergeable)
	if n := kmgEvents(t, r); n != before {
		t.Fatalf("second pass recorded %d events, want none\n%s", n-before, r.out)
	}
	if got := kpsBranch(t, r.env); got.PublishedSHA != br.PublishedSHA || got.HeadSHA != br.HeadSHA {
		t.Fatalf("second pass moved the branch from %+v to %+v", br, got)
	}
}

func TestMergeableNotSetUnlessMarkedReady(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, id, status string
		prepare          func(t *testing.T, r *readyEnv)
	}{
		{"failed ready hook", taskID, store.TaskCIGreen, func(t *testing.T, r *readyEnv) {
			if err := os.WriteFile(r.fail, nil, 0o644); err != nil {
				t.Fatal(err)
			}
		}},
		// c depends on a, which is published and not landed.
		{"unlanded dependency", readyChild, store.TaskCIGreen, func(t *testing.T, r *readyEnv) {
			head := kpsBranch(t, r.env).PublishedSHA
			if err := r.o.Store.SaveBranch(context.Background(), store.Branch{TaskID: readyChild, Name: "mill/" + readyChild,
				Base: "mill/" + taskID, BaseSHA: head, HeadSHA: head, PublishedRef: "review/c", PublishedSHA: head}); err != nil {
				t.Fatal(err)
			}
			storetest.SetStatus(t, r.o.Store, readyChild, store.TaskCIGreen)
		}},
		{"pending combined check", taskID, store.TaskCIGreen, func(t *testing.T, r *readyEnv) {
			otherGoalTask(t, r, "shared.txt", "other side\n")
		}},
		{"red CI", taskID, store.TaskCIRed, func(*testing.T, *readyEnv) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			r := readySetup(t)
			r.publishA(t, tc.status)
			tc.prepare(t, r)
			r.readyPass(t)
			kmgWantStatus(t, r, tc.id, tc.status)
			if n := r.markedReady(t, tc.id); n != 0 {
				t.Fatalf("%d marked-ready events, want none\n%s", n, r.out)
			}
		})
	}
}

func TestMergeableWithoutAnotherReadyHookWhenMarkedBefore(t *testing.T) {
	t.Parallel()
	for name, claimed := range map[string]bool{"free": false, "claimed by another step": true} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := readySetup(t)
			r.publishA(t, store.TaskCIGreen)
			kmgRecordMarked(t, r)
			if claimed {
				if err := r.o.Store.ClaimTasks(context.Background(), store.NewClaimer("run-sync"), []string{taskID}); err != nil {
					t.Fatal(err)
				}
			}
			if hooks := r.readyPass(t); len(hooks) != 0 || r.sent(t) != 0 {
				t.Fatalf("hooks = %+v, %d sent; want no ready event for a commit marked before", hooks, r.sent(t))
			}
			kmgWantStatus(t, r, taskID, store.TaskMergeable)
			kmgMarkedAt(t, r)
		})
	}
}

func TestMergeableTaskWhosePublishedTreeDiffersFromHeadIsRepublished(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	r.readyPass(t)
	kmgWantStatus(t, r, taskID, store.TaskMergeable)
	old := kpsBranch(t, r.env).PublishedSHA
	head := r.moveHeadPastPublished(t)

	if hooks := r.readyPass(t); len(hooks) != 0 {
		t.Fatalf("hooks = %+v, want no ready event before CI passed at the new commit", hooks)
	}
	kmgWantStatus(t, r, taskID, store.TaskPublished)
	br := kpsBranch(t, r.env)
	if br.PublishedSHA == old || treeOf(t, r.root, br.PublishedSHA) != treeOf(t, r.root, head) {
		t.Fatalf("published %s (before %s), want a commit with the tree of head %s\n%s", br.PublishedSHA, old, head, r.out)
	}

	// CI passes at the new commit: it is marked ready again and becomes mergeable.
	storetest.SetStatus(t, r.o.Store, taskID, store.TaskCIGreen)
	if hooks := r.readyPass(t); len(hooks) != 1 || !hooks[0].OK || hooks[0].HeadSHA != br.PublishedSHA {
		t.Fatalf("hooks = %+v, want one ready event at %s\n%s", hooks, br.PublishedSHA, r.out)
	}
	kmgWantStatus(t, r, taskID, store.TaskMergeable)
}

func TestMergeableTaskCountsAsGatedForTheCombinedCheck(t *testing.T) {
	t.Parallel()
	for name, sameTree := range map[string]bool{"published tree is the head's": true, "published tree differs": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e, a, b := ccgSetup(t)
			rev, want := "origin/main", []string{b}
			if sameTree {
				rev, want = headOf(t, &readyEnv{env: &env{o: e.o}}, a), []string{a, b}
			}
			ccgDefer(t, e.o, a, ccgRebuilt(t, e.root, rev), store.TaskMergeable)
			res, err := Combined(context.Background(), e.o)
			if err != nil {
				t.Fatalf("Combined: %v\n%s", err, e.out)
			}
			if res.Ran != sameTree || !slices.Equal(res.Branches, want) {
				t.Fatalf("result = %+v; want %v counted\n%s", res, want, e.out)
			}
		})
	}
}
