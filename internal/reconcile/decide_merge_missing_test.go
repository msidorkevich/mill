package reconcile_test

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/reconcile"
	"github.com/msidorkevich/mill/internal/store"
)

// mergeMissingSnap is a published g/b stacked on published g/a, whose review branch the forge
// reports as f, while g/a's review is not in the base.
func mergeMissingSnap(f reconcile.ParentForge) reconcile.Snapshot {
	a := published(task("g/a", store.TaskPublished, "main", "ha"), "rev/a", "ha")
	b := publishedOn(withParent(published(task("g/b", store.TaskPublished, "mill/g/a", "hb2", "g/a"), "rev/b", "hb1"), true), "ha")
	b.Parents = map[string]reconcile.ParentForge{"g/a": f}
	return snap(a, b)
}

func TestDecideSkipsChildOfForgeMergedParentMissingFromBase(t *testing.T) {
	a := find(t, reconcile.Decide(mergeMissingSnap(reconcile.ForgeMerged)), "g/b")
	if a.Kind != reconcile.Skip || a.MergeMissing != "g/a" {
		t.Fatalf("g/b = %+v, want a skip marked MergeMissing g/a", a)
	}
	if want := "parent merged on the forge but not yet in main; skipped for this pass"; a.Reason != want {
		t.Errorf("reason = %q, want %q", a.Reason, want)
	}
}

func TestDecideBlocksChildOfDeletedParentReviewAtOnceNotMergeMissing(t *testing.T) {
	a := find(t, reconcile.Decide(mergeMissingSnap(reconcile.ForgeGone)), "g/b")
	if a.Kind != reconcile.Block || a.MergeMissing != "" {
		t.Fatalf("g/b = %+v, want a block not marked MergeMissing", a)
	}
	if !strings.Contains(a.Reason, "rev/a, the review branch of its parent g/a, was deleted on origin") {
		t.Errorf("reason = %q, want the deleted-review block message", a.Reason)
	}
}
