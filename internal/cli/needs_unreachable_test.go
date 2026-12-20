package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// nuSetHold stores an unreachable run hold of pid for the repository at root.
func nuSetHold(t *testing.T, root string, pid int) {
	t.Helper()
	s := openTestStore(t, root)
	h := store.RunHold{Kind: store.RunHoldUnreachable, What: "dial tcp: no route", Since: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), PID: pid}
	if err := s.SetRunHold(context.Background(), project.PathsAt(root).Root, h); err != nil {
		t.Fatal(err)
	}
}

func TestNeedsUnreachablePrintsNetworkLineForLiveRunHold(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdScopedRunLock(t, root, runlock.Scope{})
	nuSetHold(t, root, os.Getpid())
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	want := "network — the API or origin cannot be reached since 2026-01-02T03:04:05Z: no agent starts or publishes until it can (dial tcp: no route)\n"
	if !strings.Contains(r.stdout, want) || strings.Contains(r.stdout, want[:len(want)-1]+"  ->") {
		t.Errorf("needs lacks the network line %q without a command:\n%s", want, r.stdout)
	}
	j := run(t, root, nil, "needs", "--json")
	var doc needsDocument
	if err := json.Unmarshal([]byte(j.stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, j.stdout)
	}
	found := false
	for _, it := range doc.Items {
		if it.Kind == needs.KindUnreachable {
			found = it.Info
		}
	}
	if !found {
		t.Errorf("needs --json lacks an informational unreachable item:\n%s", j.stdout)
	}
}

func TestNeedsUnreachableHoldOfOtherProcessIsNotListed(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	holdScopedRunLock(t, root, runlock.Scope{})
	nuSetHold(t, root, os.Getpid()+1)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if strings.Contains(r.stdout, "network") {
		t.Errorf("needs lists a hold of another process:\n%s", r.stdout)
	}
}

func TestNeedsUnreachableBlockedTaskIsNotListed(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	s := openTestStore(t, root)
	if err := s.SetTaskStatus(context.Background(), "g1/a", store.TaskBlocked, store.PhaseGate, "unreachable: the API cannot be reached"); err != nil {
		t.Skipf("cannot block directly: %v", err)
	}
	for _, k := range needsKinds(t, root, "g1") {
		if k == needs.KindDecide {
			t.Errorf("an unreachable-blocked task is listed as a decision")
		}
	}
}
