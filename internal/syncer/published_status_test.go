package syncer

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestSyncLandsMergedCIGreenAndCIRedTasks(t *testing.T) {
	t.Parallel()
	o, bare, _ := lbFixture(t, []string{"green", "red", "mergeable", "open"}, "green", "red", "mergeable", "open")
	ctx := context.Background()
	storetest.SetStatus(t, o.Store, "green", store.TaskCIGreen)
	storetest.SetStatus(t, o.Store, "red", store.TaskCIRed)
	storetest.SetStatus(t, o.Store, "mergeable", store.TaskMergeable)
	storetest.SetStatus(t, o.Store, "open", store.TaskMergeable)
	lbMergeIntoRemote(t, o, bare, "green", "red", "mergeable")

	res, err := Sync(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"green", "red", "mergeable"} {
		if got := landAnyStatus(t, o, id); got != store.TaskLanded || !landAnyLanded(res, id) {
			t.Errorf("%s: status = %s, landed = %+v; want it landed", id, got, res.Landed)
		}
		br, err := o.Store.GetBranch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if evs := lbLandedEvents(t, o, id); len(evs) != 1 || evs[0]["published_sha"] != br.PublishedSHA {
			t.Errorf("%s: task-landed events = %v, want one at %s", id, evs, br.PublishedSHA)
		}
	}
	if got := landAnyStatus(t, o, "open"); got != store.TaskMergeable {
		t.Errorf("open: status = %s, want it left mergeable", got)
	}
}

func TestLandIfMergedLandsCIGreenAndCIRedTask(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			o, bare, _ := landCheckPublished(t)
			storetest.SetStatus(t, o.Store, "t", st)
			landCheckMerge(t, bare)
			git(t, o.Paths.Root, "fetch", "-q", "origin")
			landed, _, err := LandIfMerged(context.Background(), o, "t")
			if err != nil || !landed {
				t.Fatalf("LandIfMerged = %v, %v; want it landed", landed, err)
			}
			if got := landAnyStatus(t, o, "t"); got != store.TaskLanded {
				t.Errorf("status = %s, want landed", got)
			}
		})
	}
}

// sypStack is stackedGoal with both tasks published at their heads and then in status. The
// gate of g1/b is red once it is restacked and is only reported, so nothing is re-published.
func sypStack(t *testing.T, status string) Options {
	t.Helper()
	o := stackedGoal(t, true)
	ctx := context.Background()
	for _, id := range []string{"g1/a", "g1/b"} {
		br, err := o.Store.GetBranch(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		br.PublishedRef, br.PublishedSHA = "review/"+id, br.HeadSHA
		if err := o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		git(t, o.Paths.Root, "push", "-q", "origin", br.HeadSHA+":refs/heads/"+br.PublishedRef)
		storetest.SetStatus(t, o.Store, id, store.TaskPublished)
		storetest.SetStatus(t, o.Store, id, status)
	}
	o.SkipCIStatus = true
	return o
}

func TestSyncRestacksTaskInEveryPublishedStatus(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskPublished, store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		for _, blocked := range []bool{false, true} {
			name := st
			if blocked {
				name += " blocked by a restack"
			}
			t.Run(name, func(t *testing.T) {
				t.Parallel()
				ctx := context.Background()
				o := sypStack(t, st)
				if blocked {
					if err := o.Store.BlockRestack(ctx, "g1/b", st, "conflict"); err != nil {
						t.Fatal(err)
					}
				}
				res, err := Sync(ctx, o)
				if err != nil {
					t.Fatal(err)
				}
				if len(res.Restacked) != 1 || res.Restacked[0].TaskID != "g1/b" || len(res.GateRed) != 1 || len(res.Blocked) != 0 {
					t.Fatalf("result = %+v, want g1/b restacked and gated", res)
				}
				if restored := len(res.Restored) == 1 && res.Restored[0] == (Restored{TaskID: "g1/b", Status: st}); restored != blocked {
					t.Errorf("restored = %+v, want g1/b restored: %v", res.Restored, blocked)
				}
				if got := landAnyStatus(t, o, "g1/b"); got != st {
					t.Errorf("status = %s, want %s", got, st)
				}
				a, err := o.Store.GetBranch(ctx, "g1/a")
				if err != nil {
					t.Fatal(err)
				}
				b, err := o.Store.GetBranch(ctx, "g1/b")
				if err != nil {
					t.Fatal(err)
				}
				if in, err := gitx.IsAncestor(ctx, o.Paths.Root, a.HeadSHA, b.HeadSHA); err != nil || !in {
					t.Errorf("g1/b holds its parent's head: %v, %v; want true", in, err)
				}
			})
		}
	}
}

func TestReviewOffItsParentIsStaleInEveryPublishedStatus(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskPublished, store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			o := sypStack(t, st) // g1/b is published on the commit g1/a had before it moved
			tk, err := o.Store.GetTask(ctx, "g1/b")
			if err != nil {
				t.Fatal(err)
			}
			br, err := o.Store.GetBranch(ctx, "g1/b")
			if err != nil {
				t.Fatal(err)
			}
			res := newResult(o)
			if stale, err := newSyncer(o, &res, nil).publishedStale(ctx, tk, br); err != nil || !stale {
				t.Errorf("publishedStale = %v, %v; want true", stale, err)
			}
		})
	}
}

func TestSyncRepublishesRestackedTaskAsPublished(t *testing.T) {
	t.Parallel()
	for _, st := range []string{store.TaskPublished, store.TaskCIGreen, store.TaskCIRed, store.TaskMergeable} {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			o := sypStack(t, st)
			o.Cfg.CheckCmd = "true"
			o.Cfg.PublishStacked = true
			// Publishing needs each task's verdict.
			for _, id := range []string{"g1/a", "g1/b"} {
				if _, err := o.Store.AppendEvent(ctx, "task-verdict", "", id, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
					t.Fatal(err)
				}
			}
			before, err := o.Store.GetBranch(ctx, "g1/b")
			if err != nil {
				t.Fatal(err)
			}
			res, err := Sync(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			after, err := o.Store.GetBranch(ctx, "g1/b")
			if err != nil {
				t.Fatal(err)
			}
			if after.HeadSHA == before.HeadSHA || after.PublishedSHA == before.PublishedSHA ||
				len(res.Republished) != 1 || res.Republished[0].TaskID != "g1/b" || res.Republished[0].SHA != after.PublishedSHA {
				t.Errorf("g1/b head %s, published %s, was %s; want it restacked and re-published; result %+v", after.HeadSHA, after.PublishedSHA, before.HeadSHA, res)
			}
			if got := landAnyStatus(t, o, "g1/b"); got != store.TaskPublished {
				t.Errorf("status = %s, want published", got)
			}
		})
	}
}
