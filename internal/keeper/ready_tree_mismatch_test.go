package keeper

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/strx"
)

// moveHeadPastPublished gives the green published task a a new commit adding more.txt, which
// its published commit lacks, and returns the new head.
func (r *readyEnv) moveHeadPastPublished(t *testing.T) string {
	t.Helper()
	br := kpsBranch(t, r.env)
	head := writeCommit(t, br.Worktree, "more.txt", "more\n", "more work")
	br.HeadSHA, br.GateSHA = head, ""
	if err := r.o.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	return head
}

func treeOf(t *testing.T, root, rev string) string {
	t.Helper()
	tree, err := gitx.TreeOf(context.Background(), root, rev)
	if err != nil {
		t.Fatal(err)
	}
	return tree
}

func TestReadyForReviewRepublishesGreenTaskWhosePublishedTreeDiffersFromHead(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	old := kpsBranch(t, r.env).PublishedSHA
	head := r.moveHeadPastPublished(t)

	if hooks := r.readyPass(t); len(hooks) != 0 || r.sent(t) != 0 {
		t.Fatalf("hooks = %+v, %d sent; want no ready event for a published commit that is not the head", hooks, r.sent(t))
	}
	br := kpsBranch(t, r.env)
	if br.PublishedSHA == old {
		t.Fatalf("published commit is still %s, want a re-publish\n%s", old, r.out)
	}
	if got, want := treeOf(t, r.root, br.PublishedSHA), treeOf(t, r.root, head); got != want {
		t.Fatalf("published tree = %s, want the head's tree %s\n%s", got, want, r.out)
	}
	want := taskID + ": published tree differs from head " + strx.Short(head) + "; re-publishing"
	if !strings.Contains(r.out.String(), want) {
		t.Errorf("output lacks %q:\n%s", want, r.out)
	}
}

func TestReadyForReviewRetriesFailedTreeMismatchRepublishNextPass(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	r.publishA(t, store.TaskCIGreen)
	old := kpsBranch(t, r.env).PublishedSHA
	head := r.moveHeadPastPublished(t)
	r.o.MergeRecheckInterval = -1
	r.o.Sleep = func(context.Context, time.Duration) error { return nil }
	r.o.Fetch = func(context.Context, string, string) error { return errors.New("remote unreachable") }

	r.readyPass(t)
	if got := kpsBranch(t, r.env).PublishedSHA; got != old {
		t.Fatalf("published commit moved to %s with the fetch failing", got)
	}
	if !strings.Contains(r.out.String(), taskID+": re-publishing failed:") || !strings.Contains(r.out.String(), "remote unreachable") ||
		!strings.Contains(r.out.String(), "tried again in the next pass") {
		t.Fatalf("failed re-publish not reported:\n%s", r.out)
	}
	if tk := kpsTask(t, r.env); tk.Status != store.TaskCIGreen {
		t.Fatalf("status = %s (%q), want still ci-green for the next pass", tk.Status, tk.Reason)
	}

	r.o.Fetch = nil
	r.readyPass(t)
	br := kpsBranch(t, r.env)
	if br.PublishedSHA == old || treeOf(t, r.root, br.PublishedSHA) != treeOf(t, r.root, head) {
		t.Fatalf("next pass did not re-publish the head: published %s\n%s", br.PublishedSHA, r.out)
	}
}

func TestReadyForReviewLogsUnlandedDependencyOncePerHead(t *testing.T) {
	t.Parallel()
	r := readySetup(t)
	ctx := context.Background()
	r.publishA(t, store.TaskCIGreen)
	// c is published with a tree that differs from its head and a still open: it waits for a,
	// it is not re-published.
	pub := kpsBranch(t, r.env).PublishedSHA
	cb := store.Branch{TaskID: readyChild, Name: "mill/" + readyChild, Base: "mill/" + taskID, BaseSHA: pub, HeadSHA: r.base, PublishedRef: "review/c", PublishedSHA: pub}
	if err := r.o.Store.SaveBranch(ctx, cb); err != nil {
		t.Fatal(err)
	}
	if err := r.o.Store.RecordTaskPublished(ctx, "g1", readyChild, store.TaskPublishedData{SHA: pub, Onto: "main"}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, r.o.Store, readyChild, store.TaskCIGreen)

	want := readyChild + ": not marked ready for review at " + strx.Short(pub) + ": waits for " + taskID + " to land"
	for range 2 {
		hooks := r.readyPass(t)
		for _, h := range hooks {
			if h.TaskID == readyChild {
				t.Fatalf("hooks = %+v, want no ready event for %s", hooks, readyChild)
			}
		}
	}
	if n := strings.Count(r.out.String(), want); n != 1 {
		t.Fatalf("%q logged %d times over two passes, want once:\n%s", want, n, r.out)
	}
	if strings.Contains(r.out.String(), readyChild+": published tree differs") {
		t.Fatalf("%s was re-published with an unlanded dependency:\n%s", readyChild, r.out)
	}
	if got := mustBranch(t, r.o.Store, readyChild).PublishedSHA; got != pub {
		t.Fatalf("published commit of %s moved to %s", readyChild, got)
	}
}

func mustBranch(t *testing.T, s *store.Store, id string) store.Branch {
	t.Helper()
	br, err := s.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br
}
