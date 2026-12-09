package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// wrdStore opens the store of the mill repository at root.
func wrdStore(t *testing.T, root string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestGoalShowPrintsWaitingReason(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := planRepo(t)
	run(t, root, nil, "plan", "--file", writePlan(t, validPlan))
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	s := wrdStore(t, root)
	storetest.SetStatus(t, s, "g1/b", store.TaskVerified)
	if err := s.ApproveTask(ctx, "g1/b", 1); err != nil {
		t.Fatal(err)
	}
	const reason = "publishes when g1/a lands; run mill sync g1 to land it"
	if _, err := s.RecordApprovalWaiting(ctx, "g1/b", 1, reason); err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "b: "+reason+"\n") {
		t.Fatalf("goal show does not print the waiting reason %q: %+v", reason, r)
	}
	if j := run(t, root, nil, "goal", "show", "g1", "--json"); j.code != ExitOK || strings.Contains(j.stdout, "publishes when") {
		t.Errorf("goal show --json changed: %+v", j)
	}

	storetest.SetStatus(t, s, "g1/b", store.TaskFailed)
	r = run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || strings.Contains(r.stdout, "publishes when") {
		t.Errorf("goal show prints the reason after b failed: %+v", r)
	}
}
