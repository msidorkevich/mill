package cleanup

import (
	"context"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestMergedChildRepublishedCIGreenOrCIRedLetsParentReviewBranchBeDeleted(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			sr := newStackedReviews(t)
			storetest.SetStatus(t, sr.o.Store, sr.b, status)
			sr.mergeIntoParent(t, sr.child1)
			r, err := Task(context.Background(), sr.o, sr.a)
			if err != nil {
				t.Fatal(err)
			}
			if r.RemoteBranch != "review/"+sr.a || len(r.Failures) != 0 || len(r.Skipped) != 0 {
				t.Fatalf("result = %+v", r)
			}
			if got := sr.remoteHead(t, sr.a); got != "" {
				t.Errorf("review/%s still on the remote at %s", sr.a, got)
			}
		})
	}
}

func TestMergedChildStillPublishedThereCIGreenOrCIRedKeepsParentReviewBranch(t *testing.T) {
	t.Parallel()
	for _, status := range []string{store.TaskCIGreen, store.TaskCIRed} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			sr := newStackedReviews(t)
			storetest.SetStatus(t, sr.o.Store, sr.b, status)
			moved := sr.mergeIntoParent(t, sr.child2)
			assertLeftAlone(t, sr, moved, "commit ")
		})
	}
}
