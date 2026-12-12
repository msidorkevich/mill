package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// baseMovedCheck rebases child and checks that it reports the base moved to tip with the
// unlanded dependencies deps, and that the branch and its record are unchanged.
func baseMovedCheck(t *testing.T, root, child, tip, deps, goal string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	before, err := s.GetBranch(ctx, child)
	if err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "task", "rebase", child)
	want := child + " contains its dependencies, but main moved to " + strx.ShortN(tip, 10) + " and its unlanded dependencies " + deps +
		" are not on it yet; run `mill run " + goal + " --retry-blocked` to restack them onto main and retry"
	if r.code != ExitError || !strings.Contains(r.stderr, want) || strings.Contains(r.stdout+r.stderr, "already up to date") {
		t.Fatalf("rebase: %+v, want %q", r, want)
	}
	after, err := s.GetBranch(ctx, child)
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("row changed: %+v -> %+v", before, after)
	}
	if head := gitC(t, root, "rev-parse", before.Name); head != before.HeadSHA {
		t.Errorf("branch head = %s, want %s", head, before.HeadSHA)
	}
	if tk, err := s.GetTask(ctx, child); err != nil || tk.Status != store.TaskBlocked {
		t.Errorf("task = %+v, %v, want still blocked", tk, err)
	}
}

func baseMovedUpToDate(t *testing.T, root, child string) {
	t.Helper()
	r := run(t, root, nil, "task", "rebase", child)
	if r.code != ExitOK || !strings.Contains(r.stdout, child+" is already up to date") {
		t.Fatalf("rebase: %+v", r)
	}
}

func TestTaskRebaseBaseMovedWithUnlandedDependency(t *testing.T) {
	t.Parallel()
	root := trlChain(t)
	baseMovedUpToDate(t, root, "g2/b")
	tip := commitOnMain(t, root, "m.txt", "m\n")
	baseMovedCheck(t, root, "g2/b", tip, "g2/a", "g2")
}

func TestTaskRebaseBaseMovedOnRemoteWithUnlandedDependency(t *testing.T) {
	t.Parallel()
	root := trlChain(t)
	addRemote(t, root)
	// Only the local base branch moves: the remote one decides.
	old := gitC(t, root, "rev-parse", "main")
	commitOnMain(t, root, "local.txt", "l\n")
	baseMovedUpToDate(t, root, "g2/b")
	gitC(t, root, "reset", "-q", "--hard", old)

	tip := baseTipAdvanceRemote(t, root, map[string]string{"m.txt": "m\n"})
	baseMovedCheck(t, root, "g2/b", tip, "g2/a", "g2")
}

func TestTaskRebaseBaseMovedWithUnlandedFanInDependencies(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	setStatus(t, root, "g1/c", store.TaskBlocked)
	baseMovedUpToDate(t, root, "g1/c")
	tip := commitOnMain(t, root, "m.txt", "m\n")
	baseMovedCheck(t, root, "g1/c", tip, "g1/a, g1/b", "g1")
}
