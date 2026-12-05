package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// emptyPubChain runs the chain goal g2 (b depends on a) to verified, then gives a's branch a
// commit that removes a.txt again, so a has no net change against main, and sets b back to
// pending.
func emptyPubChain(t *testing.T) (root, bare string) {
	t.Helper()
	ctx := context.Background()
	root, bare = chainPublished(t, false)
	s := openTestStore(t, root)
	br, err := s.GetBranch(ctx, "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, br.Worktree, "rm", "-q", "a.txt")
	gitC(t, br.Worktree, "commit", "-q", "-m", "undo a")
	br.HeadSHA = gitC(t, br.Worktree, "rev-parse", "HEAD")
	br.GateSHA = br.HeadSHA
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "g2/b", store.TaskPending, "", ""); err != nil {
		t.Fatal(err)
	}
	return root, bare
}

func TestEmptyPubApproveLandsWithoutPullRequest(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, bare := emptyPubChain(t)

	r := run(t, root, nil, "review", "approve", "g2/a")
	if r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if !strings.Contains(r.stdout, "Landed g2/a without a pull request: no net change (empty).\n") {
		t.Errorf("stdout lacks the empty landing line:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "Published") || strings.Contains(r.stdout, "pull request from") {
		t.Errorf("stdout reports a publish:\n%s", r.stdout)
	}
	if ref, ok := remoteRefs(t, bare)["refs/heads/review/g2/a"]; ok {
		t.Errorf("review/g2/a was pushed at %s", ref)
	}
	s := openTestStore(t, root)
	if tk, _ := s.GetTask(ctx, "g2/a"); tk.Status != store.TaskLanded {
		t.Errorf("g2/a status = %s, want landed", tk.Status)
	}
	if ev := lastEvent(t, s, "g2/a", "task-landed"); ev["method"] != "empty" {
		t.Errorf("task-landed event = %v, want method empty", ev)
	}

	// The dependent runs: its dependency counts as landed.
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if tk, _ := s.GetTask(ctx, "g2/b"); tk.Status == store.TaskPending {
		t.Errorf("g2/b is still pending after a run; its landed dependency did not let it start")
	}
}
