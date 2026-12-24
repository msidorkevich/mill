package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// prepFollowBranch returns the recorded branch of task id.
func prepFollowBranch(t *testing.T, e *env, id string) store.Branch {
	t.Helper()
	br, err := e.p.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br
}

// prepFollowRun runs task id and requires it to end verified.
func prepFollowRun(t *testing.T, e *env, id string) {
	t.Helper()
	if out := e.run(t, id); out.Status != store.TaskVerified {
		t.Fatalf("%s: %+v\n%s", id, out, e.out)
	}
}

// prepFollowPending puts task id back to pending, as a parent's redo does to its dependents.
func prepFollowPending(t *testing.T, e *env, id string) {
	t.Helper()
	if err := e.p.Store.SetTaskStatus(context.Background(), id, store.TaskPending, "", ""); err != nil {
		t.Fatal(err)
	}
}

// prepFollowRedo replaces the commits of task id's branch with a new version of its change
// (file holding body), as a redone attempt does, records the new head and returns it.
func prepFollowRedo(t *testing.T, e *env, id, file, body string) string {
	t.Helper()
	ctx := context.Background()
	br := prepFollowBranch(t, e, id)
	if _, err := gitx.Run(ctx, br.Worktree, "reset", "-q", "--hard", br.StartSHA); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(br.Worktree, file), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := gitx.CommitAll(ctx, br.Worktree, "mill: "+id+" attempt 2\n\nMill-Task: "+id+"\n")
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA = head
	if err := e.p.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	return head
}

// prepFollowHas reports whether commit sha is in the history of head.
func prepFollowHas(t *testing.T, e *env, sha, head string) bool {
	t.Helper()
	ok, err := gitx.IsAncestor(context.Background(), e.root, sha, head)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

func prepFollowFile(t *testing.T, e *env, rev, path string) string {
	t.Helper()
	got, err := gitx.Run(context.Background(), e.root, "show", rev+":"+path)
	if err != nil {
		t.Fatalf("read %s at %s: %v", path, rev, err)
	}
	return got
}

func TestPrepareFollowRedoneParentStartsOnNewParentHead(t *testing.T) {
	t.Parallel()
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n"), goalImpl("b.txt", "b\n"), goalImpl("c.txt", "c\n"),
			goalImpl("b.txt", "b again\n"), goalImpl("c.txt", "c again\n")},
		runner.RoleVerifier: {verdict("pass"), verdict("pass"), verdict("pass"), verdict("pass"), verdict("pass")},
	}, nil)
	e.goal(t, nil, []string{"a"}, []string{"b"})
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		prepFollowRun(t, e, id)
	}
	oldA := prepFollowBranch(t, e, "g1/a").HeadSHA
	oldB := prepFollowBranch(t, e, "g1/b").HeadSHA

	newA := prepFollowRedo(t, e, "g1/a", "a.txt", "a redone\n")
	prepFollowPending(t, e, "g1/b")
	prepFollowPending(t, e, "g1/c")

	prepFollowRun(t, e, "g1/b")
	bb := prepFollowBranch(t, e, "g1/b")
	if bb.StartSHA != newA {
		t.Fatalf("b's StartSHA = %s, want a's new head %s\n%s", bb.StartSHA, newA, e.out)
	}
	if !prepFollowHas(t, e, newA, bb.HeadSHA) {
		t.Fatalf("b's head %s lacks a's new head %s", bb.HeadSHA, newA)
	}
	if prepFollowHas(t, e, oldA, bb.HeadSHA) {
		t.Fatalf("b's head %s still holds a's old head %s", bb.HeadSHA, oldA)
	}
	if got := prepFollowFile(t, e, bb.HeadSHA, "a.txt"); got != "a redone" {
		t.Fatalf("a.txt on b = %q, want a's new version", got)
	}
	if got := prepFollowFile(t, e, bb.HeadSHA, "b.txt"); got != "b again" {
		t.Fatalf("b.txt on b = %q", got)
	}

	prepFollowRun(t, e, "g1/c")
	bc := prepFollowBranch(t, e, "g1/c")
	if bc.StartSHA != bb.HeadSHA {
		t.Fatalf("c's StartSHA = %s, want b's new head %s\n%s", bc.StartSHA, bb.HeadSHA, e.out)
	}
	if prepFollowHas(t, e, oldB, bc.HeadSHA) || prepFollowHas(t, e, oldA, bc.HeadSHA) {
		t.Fatalf("c's head %s still holds an old parent head", bc.HeadSHA)
	}
	if got := prepFollowFile(t, e, bc.HeadSHA, "c.txt"); got != "c again" {
		t.Fatalf("c.txt on c = %q", got)
	}
}

func TestPrepareFollowLandedParentStartsOnBaseTip(t *testing.T) {
	t.Parallel()
	e := setup(t, `true`, runner.Script{
		runner.RoleImplementer: {goalImpl("a.txt", "a\n"), goalImpl("b.txt", "b\n"), goalImpl("b.txt", "b again\n")},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass"), verdict("pass")},
	}, nil)
	e.goal(t, nil, []string{"a"})
	prepFollowRun(t, e, "g1/a")
	prepFollowRun(t, e, "g1/b")
	ctx := context.Background()
	oldA := prepFollowBranch(t, e, "g1/a").HeadSHA

	// a lands as a squashed commit on the base branch.
	if err := os.WriteFile(filepath.Join(e.root, "a.txt"), []byte("a\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	tip, err := gitx.CommitAll(ctx, e.root, "a landed")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.p.Store.SetTaskStatus(ctx, "g1/a", store.TaskLanded, "", ""); err != nil {
		t.Fatal(err)
	}
	prepFollowPending(t, e, "g1/b")

	prepFollowRun(t, e, "g1/b")
	bb := prepFollowBranch(t, e, "g1/b")
	if bb.StartSHA != tip {
		t.Fatalf("b's StartSHA = %s, want the base tip %s\n%s", bb.StartSHA, tip, e.out)
	}
	if bb.Base != e.p.Cfg.BaseBranch || bb.BaseSHA != tip {
		t.Fatalf("b's base = %s @%s, want %s @%s", bb.Base, bb.BaseSHA, e.p.Cfg.BaseBranch, tip)
	}
	if prepFollowHas(t, e, oldA, bb.HeadSHA) {
		t.Fatalf("b's head %s still holds a's branch head %s", bb.HeadSHA, oldA)
	}
	if got := prepFollowFile(t, e, bb.HeadSHA, "b.txt"); got != "b again" {
		t.Fatalf("b.txt on b = %q", got)
	}
}
