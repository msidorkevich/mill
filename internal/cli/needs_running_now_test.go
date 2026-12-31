package cli

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// nrnGate gives task id of root a running gate command held by this live process.
func nrnGate(t *testing.T, root, id string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	if _, queued, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: id}, time.Now()); err != nil || !queued {
		t.Fatalf("queue the gate of %s: %v, %v", id, queued, err)
	}
	if c, ok, err := s.ClaimCommand(ctx, store.NewClaimer("run"), time.Now()); err != nil || !ok || c.TaskID != id {
		t.Fatalf("claim the gate of %s = %+v, %v, %v", id, c, ok, err)
	}
}

func TestNeedsShowsRunningNow(t *testing.T) {
	t.Parallel()
	root := watchRepo(t) // g1/a has a running implement attempt
	jsonBefore := run(t, root, nil, "needs", "--json")
	nrnGate(t, root, "g1/b")

	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	items, section, ok := strings.Cut(r.stdout, "\n\nRunning now:\n")
	if !ok {
		t.Fatalf("needs lacks a Running now section after a blank line:\n%s", r.stdout)
	}
	if strings.Contains(items, "gate g1/b") {
		t.Errorf("the items list the gate row:\n%s", r.stdout)
	}
	lines := strings.Split(strings.TrimSuffix(section, "\n"), "\n")
	if len(lines) != 2 || !strings.HasPrefix(lines[0], "  gate g1/b  running ") ||
		!strings.HasPrefix(lines[1], "  g1/a  implement #2  running ") {
		t.Errorf("Running now rows = %q, want the gate of g1/b then the agent of g1/a:\n%s", lines, r.stdout)
	}

	j := run(t, root, nil, "needs", "--json")
	if j.code != ExitOK || j.stdout != jsonBefore.stdout || strings.Contains(j.stdout, "Running now") {
		t.Errorf("needs --json changed with running rows:\nbefore %s\nafter %+v", jsonBefore.stdout, j)
	}
}

func TestNeedsPrintsNoRunningNowSectionWhenNothingRuns(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || r.stdout != "Nothing needs you.\n" {
		t.Errorf("needs = %+v, want only Nothing needs you.", r)
	}
}
