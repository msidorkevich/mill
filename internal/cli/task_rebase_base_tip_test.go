package cli

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// baseTipAdvanceRemote commits files on main, pushes the commit to origin only and resets the
// local main back, so that only a fetch sees it. It returns the remote base tip.
func baseTipAdvanceRemote(t *testing.T, root string, files map[string]string) string {
	t.Helper()
	old := gitC(t, root, "rev-parse", "main")
	var tip string
	for name, body := range files {
		tip = commitOnMain(t, root, name, body)
	}
	gitC(t, root, "push", "-q", "origin", "main")
	gitC(t, root, "reset", "-q", "--hard", old)
	return tip
}

// baseTipCheckOnto checks that task id's branch was rebased onto tip, recorded as based on
// main, with only want as its own change.
func baseTipCheckOnto(t *testing.T, root, id, tip, want string) {
	t.Helper()
	br, err := openTestStore(t, root).GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if br.Base != "main" || br.BaseSHA != tip || br.StartSHA != tip {
		t.Errorf("row = %+v, want base main at %s", br, tip)
	}
	if head := gitC(t, root, "rev-parse", br.Name); head != br.HeadSHA {
		t.Errorf("branch at %s, recorded %s", head, br.HeadSHA)
	}
	gitC(t, root, "merge-base", "--is-ancestor", tip, br.Name)
	if files := gitC(t, root, "diff", "--name-only", tip, br.Name); files != want {
		t.Errorf("own changes = %q, want %s", files, want)
	}
}

func TestTaskRebaseMovesTaskWithLandedDependencyOntoFetchedBaseTip(t *testing.T) {
	t.Parallel()
	root := trlChain(t)
	addRemote(t, root)
	// a landed on the remote, with another change after it; a's branch still exists.
	tip := baseTipAdvanceRemote(t, root, map[string]string{"other.txt": "o\n"})
	setStatus(t, root, "g2/a", store.TaskLanded)
	setStatus(t, root, "g2/b", store.TaskPending)

	r := run(t, root, nil, "task", "rebase", "g2/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Rebased g2/b onto main") {
		t.Fatalf("rebase: %+v", r)
	}
	if got := gitC(t, root, "rev-parse", "refs/remotes/origin/main"); got != tip {
		t.Fatalf("origin/main = %s, want fetched %s", got, tip)
	}
	baseTipCheckOnto(t, root, "g2/b", tip, "b.txt")

	r = run(t, root, nil, "task", "rebase", "g2/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g2/b is already up to date") || !strings.Contains(r.stdout, "Nothing changed.") {
		t.Fatalf("second rebase: %+v", r)
	}
	baseTipCheckOnto(t, root, "g2/b", tip, "b.txt")
}

func TestTaskRebaseOntoBaseTipConflictLeavesBranchUnchanged(t *testing.T) {
	t.Parallel()
	root := trlChain(t)
	addRemote(t, root)
	baseTipAdvanceRemote(t, root, map[string]string{"b.txt": "from main\n"})
	setStatus(t, root, "g2/a", store.TaskLanded)
	setStatus(t, root, "g2/b", store.TaskPending)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, err := s.GetBranch(ctx, "g2/b")
	if err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "task", "rebase", "--no-resolve", "g2/b")
	if r.code != ExitError || !strings.Contains(r.stderr, "conflicts") || !strings.Contains(r.stderr, "b.txt") || !strings.Contains(r.stderr, "branch is unchanged") {
		t.Fatalf("rebase: %+v", r)
	}
	after, err := s.GetBranch(ctx, "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	if after != before {
		t.Errorf("row changed: %+v -> %+v", before, after)
	}
	if head := gitC(t, root, "rev-parse", before.Name); head != before.HeadSHA {
		t.Errorf("branch head = %s, want %s", head, before.HeadSHA)
	}
	if st := gitC(t, before.Worktree, "status", "--porcelain"); st != "" {
		t.Errorf("worktree not clean: %s", st)
	}
}

func TestTaskRebaseMovesTaskWithoutDependenciesOntoFetchedBaseTip(t *testing.T) {
	t.Parallel()
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	addRemote(t, root)
	tip := baseTipAdvanceRemote(t, root, map[string]string{"m.txt": "m\n"})

	r := run(t, root, nil, "task", "rebase", "solo")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Rebased solo onto main") || !strings.Contains(r.stdout, strx.ShortN(tip, 10)) {
		t.Fatalf("rebase: %+v", r)
	}
	baseTipCheckOnto(t, root, "solo", tip, "solo.txt")
}

func TestTaskRebaseMovesFanInTaskWithLandedDependenciesOntoBaseTip(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	addRemote(t, root)
	tip := baseTipAdvanceRemote(t, root, map[string]string{"a.txt": "a\n", "b.txt": "b\n", "m.txt": "m\n"})
	setStatus(t, root, "g1/a", store.TaskLanded)
	setStatus(t, root, "g1/b", store.TaskLanded)
	setStatus(t, root, "g1/c", store.TaskBlocked)

	r := run(t, root, nil, "task", "rebase", "g1/c")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Rebased g1/c onto main") || strings.Contains(r.stdout, "Restacked") {
		t.Fatalf("rebase: %+v", r)
	}
	baseTipCheckOnto(t, root, "g1/c", tip, "c.txt")
	br, _ := openTestStore(t, root).GetBranch(context.Background(), "g1/c")
	if parent := gitC(t, root, "rev-parse", br.HeadSHA+"^"); parent != tip {
		t.Errorf("own commit's parent = %s, want base tip %s", parent, tip)
	}
}

func TestTaskRebaseReportsFailedFetch(t *testing.T) {
	t.Parallel()
	root := soloRepo(t, `{"solo.txt": "s\n"}`)
	addRemote(t, root)
	gitC(t, root, "remote", "set-url", "origin", filepath.Join(t.TempDir(), "missing.git"))
	before, err := openTestStore(t, root).GetBranch(context.Background(), "solo")
	if err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "task", "rebase", "solo")
	if r.code != ExitError || !strings.Contains(r.stderr, "fetch origin") || !strings.Contains(r.stderr, "rebase again") {
		t.Fatalf("rebase: %+v", r)
	}
	if after, _ := openTestStore(t, root).GetBranch(context.Background(), "solo"); after != before {
		t.Errorf("row changed: %+v -> %+v", before, after)
	}
}
