package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// tnpStatuses are the statuses a published review can be in: published, CI green and CI red.
var tnpStatuses = []string{store.TaskPublished, store.TaskCIGreen, store.TaskCIRed}

// tnpPublished returns a fixture whose task g1/a is published at PR URL prURL with status status.
func tnpPublished(t *testing.T, status, prURL string) *fixture {
	t.Helper()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prURL)
	f.status("g1/a", status)
	return f
}

func TestNeedsGoalWithPublishedStatusGetsNoWatchItem(t *testing.T) {
	t.Parallel()
	for _, status := range tnpStatuses {
		f := tnpPublished(t, status, "")
		if n := nnwKinds(nnwCompute(f, nnwNone))[KindNoWatch]; n != 1 {
			t.Errorf("%s: no-watch items = %d, want 1", status, n)
		}
	}
}

func TestNeedsNewPRCommentsOfPublishedStatusAreListed(t *testing.T) {
	t.Parallel()
	for _, status := range tnpStatuses {
		f := tnpPublished(t, status, prcNeedsPR)
		prcNeedsSync(f, "g1/a", "c1")
		got := prcNeedsItems(f.compute())
		if len(got) != 1 || got[0].TaskID != "g1/a" {
			t.Errorf("%s: pr-comments items = %+v, want one for g1/a", status, got)
		}
	}
}

func TestNeedsMergedCIGreenParentReadsMergedAndMillLandsIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", prURL("599"))
	f.publish("g1/b", "review/g1/a", prURL("600"))
	f.status("g1/a", store.TaskCIGreen)
	got := lines(t, f, Options{Merged: mergedTasks("g1/a")})
	want := "g1/b #600 — waits for #599 (merged; mill lands it)"
	if got["g1/b"] != want {
		t.Errorf("g1/b line = %q, want %q", got["g1/b"], want)
	}
}
