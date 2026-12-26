//go:build e2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// faninWaitRepo is a published goal g1 (a and b off main, fan-in c on both) whose tasks are
// verified, with a bare remote.
func faninWaitRepo(t *testing.T) (root, bare string) {
	t.Helper()
	root, bare = publishedGoal(t)
	manualPublish(t, root)
	return root, bare
}

// faninWaitCommit writes body to file in dir, commits it and returns the new head.
func faninWaitCommit(t *testing.T, dir, file, body string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gitC(t, dir, "add", file)
	gitC(t, dir, "commit", "-q", "-m", "write "+file)
	return gitC(t, dir, "rev-parse", "HEAD")
}

// faninWaitMoveBranch puts task id's branch on onto with one commit writing file, and records
// it in the store like a restack would.
func faninWaitMoveBranch(t *testing.T, s *store.Store, id, onto, file, body string) {
	t.Helper()
	ctx := context.Background()
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, br.Worktree, "reset", "-q", "--hard", onto)
	br.BaseSHA, br.StartSHA = onto, onto
	br.HeadSHA = faninWaitCommit(t, br.Worktree, file, body)
	br.GateSHA = br.HeadSHA
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
}

// faninWaitMoveMain commits a.txt on the remote's main, which g1/a also writes, and moves g1/b
// onto it. g1/a stays on the old base, so restacking g1/c onto b's new head conflicts at
// merging g1/a in a.txt while a has not moved. It returns the new main commit.
func faninWaitMoveMain(t *testing.T, root, bare string, s *store.Store) string {
	t.Helper()
	f := forge(t, bare)
	forgeCommit(t, f, "a.txt", "main's a\n", "main: a.txt")
	gitC(t, f, "push", "-q", "origin", "main")
	main := gitC(t, f, "rev-parse", "HEAD")
	gitC(t, root, "fetch", "-q", "origin")
	faninWaitMoveBranch(t, s, "g1/b", main, "b.txt", "b\n")
	return main
}

func TestFanInRestackWaitsForParentThenRestacksOnceItMoves(t *testing.T) {
	t.Parallel()
	root, bare := faninWaitRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	main := faninWaitMoveMain(t, root, bare, s)
	before, err := s.GetBranch(ctx, "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	// g1/a is being worked on, so sync cannot move it onto the new main.
	if err := s.ClaimTasks(ctx, store.NewClaimer("run"), []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "sync")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	if !strings.Contains(r.stdout, "waiting to restack: g1/c") || !strings.Contains(r.stdout, "parent g1/a") || strings.Contains(r.stdout, "Blocked:") {
		t.Fatalf("sync output does not show g1/c waiting on g1/a:\n%s", r.stdout)
	}
	list := run(t, root, nil, "task", "list")
	row := taskRow(list.stdout, "g1/c")
	if list.code != ExitOK || !strings.Contains(row, "waiting to restack") || strings.Contains(row, "blocked") {
		t.Fatalf("task list row of g1/c = %q, want the wait and not blocked:\n%+v", row, list)
	}
	if after, _ := s.GetBranch(ctx, "g1/c"); after != before {
		t.Errorf("branch of g1/c changed while waiting: %+v -> %+v", before, after)
	}

	// g1/a moves onto the new main, resolving the conflict there.
	if err := s.ReleaseClaims(ctx, store.NewClaimer("run"), []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	faninWaitMoveBranch(t, s, "g1/a", main, "a.txt", "a\n")
	aHead, _ := s.GetBranch(ctx, "g1/a")

	r = run(t, root, nil, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Restacked:") || !strings.Contains(r.stdout, "g1/c") ||
		strings.Contains(r.stdout, "waiting to restack") || strings.Contains(r.stdout, "Blocked:") {
		t.Fatalf("sync after the parent moved: %+v", r)
	}
	tk, err := s.GetTask(ctx, "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified || tk.RestackWait != "" {
		t.Errorf("g1/c = %s with wait %q, want verified with the wait cleared", tk.Status, tk.RestackWait)
	}
	after, _ := s.GetBranch(ctx, "g1/c")
	if after.HeadSHA == before.HeadSHA {
		t.Errorf("g1/c was not restacked: %+v", after)
	}
	if out := gitC(t, root, "merge-base", "--is-ancestor", aHead.HeadSHA, after.HeadSHA); out != "" {
		t.Errorf("merge-base output %q", out)
	}
	list = run(t, root, nil, "task", "list")
	if row := taskRow(list.stdout, "g1/c"); strings.Contains(row, "waiting") || strings.Contains(row, "blocked") {
		t.Errorf("task list row of g1/c after the restack = %q, want no wait", row)
	}
}

func TestFanInRestackBlocksAConflictOnTheParentsCurrentHeads(t *testing.T) {
	t.Parallel()
	root, _ := faninWaitRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, _ := s.GetBranch(ctx, "g1/c")
	// b moves with a commit that writes c.txt differently from c's own commit; no parent
	// is waiting to move.
	b, _ := s.GetBranch(ctx, "g1/b")
	faninWaitMoveBranch(t, s, "g1/b", b.BaseSHA, "c.txt", "from b\n")

	r := run(t, root, nil, "sync")
	if !strings.Contains(r.stdout, "Blocked:") || strings.Contains(r.stdout, "waiting to restack") {
		t.Fatalf("sync output does not block g1/c:\n%+v", r)
	}
	// A blocked task does not fail sync (only a busy task does), as before the wait existed.
	if r.code != ExitOK {
		t.Errorf("sync exited %d for a blocked task, want %d as before", r.code, ExitOK)
	}
	tk, _ := s.GetTask(ctx, "g1/c")
	if tk.Status != store.TaskBlocked || tk.RestackWait != "" || !strings.Contains(tk.Reason, "c.txt") {
		t.Errorf("g1/c = %s with wait %q, reason %q; want blocked on c.txt", tk.Status, tk.RestackWait, tk.Reason)
	}
	if after, _ := s.GetBranch(ctx, "g1/c"); after != before {
		t.Errorf("branch of g1/c changed: %+v -> %+v", before, after)
	}
	list := run(t, root, nil, "task", "list")
	if row := taskRow(list.stdout, "g1/c"); !strings.Contains(row, "blocked") {
		t.Errorf("task list row of g1/c = %q, want blocked", row)
	}
}

func TestFanInKeepPassSucceedsForAWaitingTask(t *testing.T) {
	t.Parallel()
	root, bare := faninWaitRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	faninWaitMoveMain(t, root, bare, s)
	claimer := store.NewClaimer("run")
	if err := s.ClaimTasks(ctx, claimer, []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "sync"); r.code != ExitOK || !strings.Contains(r.stdout, "waiting to restack") {
		t.Fatalf("sync: %+v", r)
	}
	// g1/a is released and the keeper moves it onto the new main, its resolver keeping a's
	// side of a.txt; its child then restacks on the same pass.
	if err := s.ReleaseClaims(ctx, claimer, []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	e2eResolveSetResolver(t, root, "g1/a", `[{"output": {"summary": "kept a", "resolved": ["a.txt"]}, "files": {"a.txt": "a\n"}}]`)

	r := run(t, root, nil, "keep")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	if strings.Contains(r.stdout, "Blocked") {
		t.Errorf("keep lists a task as blocked:\n%s", r.stdout)
	}
	tk, err := s.GetTask(ctx, "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status == store.TaskBlocked || tk.RestackWait != "" {
		t.Errorf("g1/c = %s with wait %q after keep, want it restacked and the wait cleared (%q)", tk.Status, tk.RestackWait, tk.Reason)
	}
}
