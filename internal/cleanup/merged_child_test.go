package cleanup

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

// stackedReviews is a repository with a bare remote and goal tasks <g>/a (landed, published
// at parent on review/<g>/a) and <g>/b (published first at child1, then republished at child2
// on review/<g>/b).
type stackedReviews struct {
	o                      Options
	g, a, b                string
	parent, child1, child2 string
	bare                   string
}

func newStackedReviews(t *testing.T) stackedReviews {
	t.Helper()
	ctx := context.Background()
	root := t.TempDir()
	git(t, root, "init", "-q", "-b", "main")
	git(t, root, "commit", "-q", "--allow-empty", "-m", "init")
	bare := filepath.Join(t.TempDir(), "remote.git")
	git(t, root, "clone", "-q", "--bare", root, bare)
	git(t, root, "remote", "add", "origin", bare)

	commit := func(name, msg string) string {
		if err := os.WriteFile(filepath.Join(root, name), []byte(msg+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		git(t, root, "add", name)
		git(t, root, "commit", "-q", "-m", msg)
		return git(t, root, "rev-parse", "HEAD")
	}
	git(t, root, "checkout", "-q", "-b", "wa", "main")
	parent := commit("a.txt", "a")
	git(t, root, "checkout", "-q", "-b", "wb1", parent)
	child1 := commit("b.txt", "b1")
	git(t, root, "checkout", "-q", "-b", "wb2", parent)
	child2 := commit("b.txt", "b2")
	git(t, root, "checkout", "-q", "main")

	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	goal, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := func(id string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "s", Acceptance: []string{"ok"},
			Checks: []string{"go test ./x/"}, Owns: []string{id + ".go"}, Size: "S"}
	}
	sa, sb := spec("a"), spec("b")
	sb.DependsOn = []string{"a"}
	if err := s.ApproveGoal(ctx, goal.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{sa, sb}}); err != nil {
		t.Fatal(err)
	}
	g := goal.ID
	a, b := g+"/a", g+"/b"
	publish := func(id, sha string) {
		git(t, root, "push", "-q", "-f", "origin", sha+":refs/heads/review/"+id)
		if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", PublishedRef: "review/" + id, PublishedSHA: sha}); err != nil {
			t.Fatal(err)
		}
		if err := s.RecordTaskPublished(ctx, g, id, store.TaskPublishedData{SHA: sha}); err != nil {
			t.Fatal(err)
		}
	}
	publish(a, parent)
	publish(b, child1)
	publish(b, child2)
	storetest.SetStatus(t, s, a, store.TaskLanded)
	storetest.SetStatus(t, s, b, store.TaskPublished)
	o := Options{Store: s, Root: root, Remote: "origin", DeleteRemote: true, Claimer: store.NewClaimer("clean")}
	return stackedReviews{o: o, g: g, a: a, b: b, parent: parent, child1: child1, child2: child2, bare: bare}
}

// pushParent pushes the work tree's HEAD (a commit on top of parent) to review/<g>/a and
// returns it.
func (sr stackedReviews) pushParent(t *testing.T) string {
	t.Helper()
	git(t, sr.o.Root, "push", "-q", "origin", "HEAD:refs/heads/review/"+sr.a)
	return git(t, sr.o.Root, "rev-parse", "HEAD")
}

// mergeIntoParent merges the given commits one after another into review/<g>/a on the
// remote and returns its new head.
func (sr stackedReviews) mergeIntoParent(t *testing.T, shas ...string) string {
	t.Helper()
	git(t, sr.o.Root, "checkout", "-q", "-B", "merge", sr.parent)
	for _, sha := range shas {
		git(t, sr.o.Root, "merge", "-q", "--no-ff", "-m", "Merge "+sha, sha)
	}
	return sr.pushParent(t)
}

func (sr stackedReviews) remoteHead(t *testing.T, id string) string {
	t.Helper()
	out := git(t, sr.bare, "for-each-ref", "--format=%(objectname)", "refs/heads/review/"+id)
	return strings.TrimSpace(out)
}

func TestMergedChildRepublishedElsewhereLetsParentReviewBranchBeDeleted(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	sr.mergeIntoParent(t, sr.child1)
	var out bytes.Buffer
	sr.o.Out = &out
	r, err := Task(context.Background(), sr.o, sr.a)
	if err != nil {
		t.Fatal(err)
	}
	if r.RemoteBranch != "review/"+sr.a || len(r.Failures) != 0 || len(r.Skipped) != 0 {
		t.Fatalf("result = %+v", r)
	}
	if got := sr.remoteHead(t, sr.a); got != "" {
		t.Errorf("review/%s still on the remote at %s", sr.a, got)
	}
	if !strings.Contains(out.String(), "deleted origin/review/"+sr.a) {
		t.Errorf("output = %q", out.String())
	}
}

func TestMergedChildOfLandedTaskLetsParentReviewBranchBeDeleted(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	storetest.SetStatus(t, sr.o.Store, sr.b, store.TaskLanded)
	sr.mergeIntoParent(t, sr.child2)
	r, err := Task(context.Background(), sr.o, sr.a)
	if err != nil {
		t.Fatal(err)
	}
	if r.RemoteBranch != "review/"+sr.a || len(r.Failures) != 0 {
		t.Fatalf("result = %+v", r)
	}
	if got := sr.remoteHead(t, sr.a); got != "" {
		t.Errorf("review/%s still on the remote at %s", sr.a, got)
	}
}

func TestMergedChildDryRunReportsWouldDeleteAndKeepsBranch(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	moved := sr.mergeIntoParent(t, sr.child1)
	var out bytes.Buffer
	sr.o.Out, sr.o.DryRun = &out, true
	r, err := Task(context.Background(), sr.o, sr.a)
	if err != nil {
		t.Fatal(err)
	}
	if r.RemoteBranch != "review/"+sr.a || !strings.Contains(out.String(), "would delete origin/review/"+sr.a) {
		t.Fatalf("result = %+v, output %q", r, out.String())
	}
	if got := sr.remoteHead(t, sr.a); got != moved {
		t.Errorf("dry run moved review/%s to %q, want %s", sr.a, got, moved)
	}
}

// assertLeftAlone checks that review/<g>/a stayed at moved and the skip reason contains want.
func assertLeftAlone(t *testing.T, sr stackedReviews, moved, want string) {
	t.Helper()
	r, err := Task(context.Background(), sr.o, sr.a)
	if err != nil {
		t.Fatal(err)
	}
	if r.RemoteBranch != "" || len(r.Failures) != 0 || len(r.Skipped) != 1 {
		t.Fatalf("result = %+v", r)
	}
	if why := r.Skipped[0].Why; !strings.Contains(why, "left alone: "+want) || r.Skipped[0].Expected {
		t.Errorf("skip = %+v, want a reason with %q", r.Skipped[0], want)
	}
	if got := sr.remoteHead(t, sr.a); got != moved {
		t.Errorf("review/%s = %q, want it left at %s", sr.a, got, moved)
	}
}

func TestMergedChildStillPublishedThereKeepsParentReviewBranch(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	moved := sr.mergeIntoParent(t, sr.child2)
	assertLeftAlone(t, sr, moved, "commit "+strx.Short(moved)+" is not a merge of a landed or republished review branch of goal "+sr.g)
}

func TestMergedChildNonMergeCommitKeepsParentReviewBranch(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	merged := sr.mergeIntoParent(t, sr.child1)
	if err := os.WriteFile(filepath.Join(sr.o.Root, "extra.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, sr.o.Root, "add", "extra.txt")
	git(t, sr.o.Root, "commit", "-q", "-m", "extra")
	moved := sr.pushParent(t)
	if moved == merged {
		t.Fatal("setup: no new commit")
	}
	assertLeftAlone(t, sr, moved, "commit "+strx.Short(moved)+" is not a merge")
}

func TestMergedChildForeignMergeKeepsParentReviewBranch(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	git(t, sr.o.Root, "checkout", "-q", "-B", "side", sr.parent)
	if err := os.WriteFile(filepath.Join(sr.o.Root, "side.txt"), []byte("s\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, sr.o.Root, "add", "side.txt")
	git(t, sr.o.Root, "commit", "-q", "-m", "side")
	side := git(t, sr.o.Root, "rev-parse", "HEAD")
	moved := sr.mergeIntoParent(t, sr.child1, side)
	assertLeftAlone(t, sr, moved, "commit "+strx.Short(moved)+" is not a merge of a landed or republished review branch of goal "+sr.g+" ("+strx.Short(side)+" is not one)")
}

func TestMergedChildParentOffFirstParentChainKeepsParentReviewBranch(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	git(t, sr.o.Root, "checkout", "-q", "-B", "other", "main")
	git(t, sr.o.Root, "merge", "-q", "--no-ff", "-m", "Merge child", sr.child1)
	moved := sr.pushParent(t)
	assertLeftAlone(t, sr, moved, "commit "+strx.Short(moved)+" does not have "+strx.Short(sr.parent)+" as its first parent")
}

func TestMergedChildRewrittenBranchKeepsParentReviewBranch(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	git(t, sr.o.Root, "checkout", "-q", "-B", "other", "main")
	git(t, sr.o.Root, "commit", "-q", "--allow-empty", "-m", "rewritten")
	git(t, sr.o.Root, "push", "-q", "-f", "origin", "HEAD:refs/heads/review/"+sr.a)
	moved := git(t, sr.o.Root, "rev-parse", "HEAD")
	assertLeftAlone(t, sr, moved, "the published commit "+strx.Short(sr.parent)+" is not an ancestor of "+strx.Short(moved))
}

func TestMergedChildDeleteKeepsConcurrentPush(t *testing.T) {
	t.Parallel()
	sr := newStackedReviews(t)
	sr.mergeIntoParent(t, sr.child1)
	// Someone else pushes to review/<g>/a after the cleanup looked at it: the remote's
	// receive-pack moves the branch just before it handles the delete.
	git(t, sr.o.Root, "commit", "-q", "--allow-empty", "-m", "concurrent")
	concurrent := git(t, sr.o.Root, "rev-parse", "HEAD")
	git(t, sr.o.Root, "push", "-q", "origin", "HEAD:refs/heads/concurrent")
	script := filepath.Join(t.TempDir(), "receive-pack")
	body := "#!/bin/sh\nunset GIT_DIR\ngit --git-dir='" + sr.bare + "' update-ref refs/heads/review/" + sr.a + " " + concurrent + " || exit 1\nexec git-receive-pack \"$@\"\n"
	testenv.WriteExecutable(t, script, []byte(body))
	git(t, sr.o.Root, "config", "remote.origin.receivepack", script)

	r, err := Task(context.Background(), sr.o, sr.a)
	if err != nil {
		t.Fatal(err)
	}
	if r.RemoteBranch != "" || len(r.Failures) != 1 || !strings.HasPrefix(r.Failures[0].Step, "delete review/"+sr.a) {
		t.Fatalf("result = %+v", r)
	}
	if got := sr.remoteHead(t, sr.a); got != concurrent {
		t.Errorf("review/%s = %q, want the concurrent push %s kept", sr.a, got, concurrent)
	}
}
