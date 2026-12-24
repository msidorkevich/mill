package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// needsCI records a ci-status event of task id at its published head with CI state, draft flag
// and forge mergeability, and applies a final state to the task.
func needsCI(t *testing.T, root, id, state string, draft bool, mergeable string) {
	t.Helper()
	s := openTestStore(t, root)
	ctx := context.Background()
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	g, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, cistatus.Event, g, id, map[string]any{"sha": br.PublishedSHA, "state": state,
		"draft": draft, "mergeable": mergeable}); err != nil {
		t.Fatal(err)
	}
	if state == "success" || state == "failure" {
		if _, err := s.SetCIStatus(ctx, id, br.PublishedSHA, state); err != nil {
			t.Fatal(err)
		}
	}
}

// needsSafe records green CI at the published head of id with the PR ready and mergeable.
func needsSafe(t *testing.T, root, id string) {
	t.Helper()
	needsCI(t, root, id, "success", false, "mergeable")
}

func TestNeedsPrintsWaitingPRWithoutCommand(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	wavesTPublish(t, root, "g1/a", "main", "https://github.com/o/r/pull/7")
	wavesTPublish(t, root, "g1/b", "main", "https://github.com/o/r/pull/8")
	needsCI(t, root, "g1/a", "success", true, "mergeable")
	needsCI(t, root, "g1/b", "pending", false, "mergeable")
	setStatus(t, root, "g1/c", store.TaskBlocked)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	for _, want := range []string{"g1/a #7 ci-green — waiting: still a draft\n", "g1/b #8 CI running — waiting: CI running at abc\n"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "merge #7") || strings.Contains(r.stdout, "merge #8") {
		t.Errorf("stdout offers a merge command for a waiting PR:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "Nothing needs you.") || !strings.Contains(r.stdout, "g1/c") {
		t.Errorf("stdout should still list the blocked g1/c:\n%s", r.stdout)
	}
}

func TestNeedsNothingNeedsYouWhenOnlyWaitingPRsRemain(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		wavesTPublish(t, root, id, "main", "")
	}
	needsCI(t, root, "g1/a", "success", false, "conflicting")
	needsCI(t, root, "g1/b", "success", false, "unknown")
	needsCI(t, root, "g1/c", "success", false, "mergeable")
	// A live `mill run` of g1 covers the goal and checks its merges.
	holdScopedRunLock(t, root, runlock.Scope{Goal: "g1"})
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.HasPrefix(r.stdout, "Nothing needs you.\n") {
		t.Errorf("stdout does not start with Nothing needs you.:\n%s", r.stdout)
	}
	for _, want := range []string{"g1/a no PR yet ci-green — waiting: forge reports conflicting\n",
		"g1/b no PR yet ci-green — waiting: forge has not reported mergeable\n",
		"g1/c no PR yet ci-green — waiting: parent g1/a to land\n"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
}
