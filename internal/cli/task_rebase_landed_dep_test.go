package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// trlChain runs the chain g2/a <- g2/b and leaves b blocked, so that it can be rebased.
func trlChain(t *testing.T) (root string) {
	t.Helper()
	root = goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	setStatus(t, root, "g2/b", store.TaskBlocked)
	return root
}

// trlDeleteBranch removes task id's worktree and local branch.
func trlDeleteBranch(t *testing.T, root, id string) {
	t.Helper()
	br, err := openTestStore(t, root).GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, root, "worktree", "remove", "--force", br.Worktree)
	gitC(t, root, "branch", "-D", br.Name)
}

// trlCheckMoved checks that b's branch contains tip and that its record is based on main.
func trlCheckMoved(t *testing.T, root, tip string) {
	t.Helper()
	br, err := openTestStore(t, root).GetBranch(context.Background(), "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	if br.Base != "main" || br.BaseSHA != tip || br.StartSHA != tip {
		t.Errorf("row = %+v, want base main at %s", br, tip)
	}
	gitC(t, root, "merge-base", "--is-ancestor", tip, br.Name)
	if files := gitC(t, root, "diff", "--name-only", tip, br.Name); files != "b.txt" {
		t.Errorf("own changes = %q, want b.txt", files)
	}
}

func TestTaskRebaseUsesRemoteBaseWhenLandedDependencyBranchIsGone(t *testing.T) {
	t.Parallel()
	root := trlChain(t)
	addRemote(t, root)
	// Land a on the remote only: the local base branch stays behind.
	old := gitC(t, root, "rev-parse", "main")
	tip := commitOnMain(t, root, "a.txt", "a\n")
	gitC(t, root, "push", "-q", "origin", "main")
	gitC(t, root, "reset", "-q", "--hard", old)
	setStatus(t, root, "g2/a", store.TaskLanded)
	trlDeleteBranch(t, root, "g2/a")

	r := run(t, root, nil, "task", "rebase", "g2/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Rebased g2/b onto main") {
		t.Fatalf("rebase: %+v", r)
	}
	trlCheckMoved(t, root, tip)
}

func TestTaskRebaseUsesLocalBaseForLandedDependencyWithoutRemote(t *testing.T) {
	t.Parallel()
	root := trlChain(t)
	tip := commitOnMain(t, root, "a.txt", "a\n")
	setStatus(t, root, "g2/a", store.TaskLanded)
	trlDeleteBranch(t, root, "g2/a")

	if r := run(t, root, nil, "task", "rebase", "g2/b"); r.code != ExitOK {
		t.Fatalf("rebase: %+v", r)
	}
	trlCheckMoved(t, root, tip)
}

func TestTaskRebaseRefusesVerifiedDependencyWithoutBranchNotLanded(t *testing.T) {
	t.Parallel()
	root := trlChain(t)
	addRemote(t, root)
	setStatus(t, root, "g2/a", store.TaskVerified)
	trlDeleteBranch(t, root, "g2/a")

	r := run(t, root, nil, "task", "rebase", "g2/b")
	if r.code != ExitError || !strings.Contains(r.stderr, "dependency branch") {
		t.Fatalf("rebase: %+v", r)
	}
}
