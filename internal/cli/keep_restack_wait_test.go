package cli

import (
	"bytes"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/syncer"
)

func TestKeepListsWaitingFanInTaskAsWaitingNotBlocked(t *testing.T) {
	t.Parallel()
	reason := "waiting to restack: parent g2/a has not moved onto its new base yet (conflict at merging g2/a in fan.txt)"
	var out bytes.Buffer
	empty, blocked := printKeeperSections(&out, &keeper.Result{Waiting: []syncer.Waiting{{TaskID: "g2/c", Reason: reason}}})
	if empty || blocked {
		t.Fatalf("empty = %v, blocked = %v; want a printed, unblocked pass\n%s", empty, blocked, out.String())
	}
	if want := "Waiting:\n  g2/c  " + reason + "; the next pass retries it\n"; !strings.Contains(out.String(), want) {
		t.Fatalf("output = %q, want it to contain %q", out.String(), want)
	}
	if strings.Contains(out.String(), "Blocked") {
		t.Fatalf("output lists the waiting task as blocked:\n%s", out.String())
	}
}
