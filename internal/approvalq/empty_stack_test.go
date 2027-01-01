package approvalq

import (
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

func TestEmptyStackReasonSaysTheTaskLandsWithItsParent(t *testing.T) {
	t.Parallel()
	err := &publish.RefusedError{Parent: "g1/a", Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/a"}, Detail: store.WaitDetailNoNetChange}, Msg: "g1/b has no net change against review/g1/a; it lands when g1/a lands"}
	if got, want := WaitingReason(err), "lands when g1/a lands: it has no net change"; got != want {
		t.Errorf("reason = %q, want %q", got, want)
	}
	if got := WaitsFor(err); !slices.Equal(got, []string{"g1/a"}) {
		t.Errorf("waits for %q, want g1/a", got)
	}
}
