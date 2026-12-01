package publish

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
)

// dbPublished publishes the fixture's task and commits a further change, so that the next
// publish has something to push.
func dbPublished(t *testing.T) (o Options, bare, sha string) {
	t.Helper()
	o, bare, br := fixture(t)
	res, err := Publish(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	advance(t, o, br, "more.txt")
	return o, bare, res.SHA
}

func TestRepublishOfDeletedBranchSaysToSync(t *testing.T) {
	t.Parallel()
	o, bare, sha := dbPublished(t)
	git(t, bare, "update-ref", "-d", "refs/heads/review/t1")

	got := Republish(context.Background(), o, nil)
	var de *BranchDeletedError
	if got.Outcome != Failed || !errors.As(got.Err, &de) {
		t.Fatalf("result = %+v, want failed with a BranchDeletedError", got)
	}
	if want := (BranchDeletedError{Ref: "review/t1", Remote: o.Cfg.Remote, PublishedSHA: sha}); *de != want {
		t.Errorf("error = %+v, want %+v", *de, want)
	}
	msg := got.Err.Error()
	for _, want := range []string{"review/t1", "was deleted", "probably because its review was merged", "t1 was not re-published", "`mill sync`"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q lacks %q", msg, want)
		}
	}
	if strings.Contains(msg, "stale info") {
		t.Errorf("message %q carries the raw git text", msg)
	}
	if _, err := gitx.RevParse(context.Background(), bare, "refs/heads/review/t1"); err == nil {
		t.Error("the deleted branch was pushed again")
	}
}

func TestRepublishOfMovedBranchIsNotReportedDeleted(t *testing.T) {
	t.Parallel()
	o, bare, _ := dbPublished(t)
	git(t, bare, "update-ref", "refs/heads/review/t1", "refs/heads/main")

	_, err := Publish(context.Background(), o)
	var de *BranchDeletedError
	if err == nil || errors.As(err, &de) || !strings.Contains(err.Error(), "if someone else moved the branch") {
		t.Errorf("err = %v, want the moved-branch push error", err)
	}
}

// Not parallel: it replaces the tree builder, which is the step between the fetch and the push
// where the remote can be made to disappear.
func TestDeletedBranchLookupFailureIsReportedWithThePushError(t *testing.T) {
	o, bare, _ := dbPublished(t)
	t.Cleanup(SetTreeBuilder(func(ctx context.Context, dir, start, head, parent string) (string, []string, error) {
		if err := os.Rename(bare, bare+".gone"); err != nil {
			return "", nil, err
		}
		return gitx.ApplyTree(ctx, dir, start, head, parent)
	}))

	_, err := Publish(context.Background(), o)
	var de *BranchDeletedError
	if err == nil || errors.As(err, &de) {
		t.Fatalf("err = %v, want the push and lookup errors", err)
	}
	for _, want := range []string{"push review/t1 to", "checking whether review/t1 still exists", "ls-remote"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("message %q lacks %q", err, want)
		}
	}
}
