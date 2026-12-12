package cli

import (
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/strx"
)

// pubSkipRepo is a goal g2 (b depends on a) with a bare remote, where g2/b has a queued
// approval and g2/a is already published at the returned commit.
func pubSkipRepo(t *testing.T) (root, bare, sha string) {
	t.Helper()
	root, bare = chainPublished(t, false)
	for _, id := range []string{"g2/b", "g2/a"} {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
	}
	sha = remoteRefs(t, bare)["refs/heads/review/g2/a"]
	if sha == "" {
		t.Fatal("g2/a was not published")
	}
	return root, bare, sha
}

func TestApproveGoalSkipsAlreadyPublishedTask(t *testing.T) {
	t.Parallel()
	root, bare, sha := pubSkipRepo(t)

	r := run(t, root, nil, "review", "approve", "--goal", "g2")
	if r.code != ExitOK || r.stderr != "" {
		t.Fatalf("approve --goal: %+v", r)
	}
	if want := "g2/a: already published at " + strx.ShortN(sha, 10) + "; skipped\n"; !strings.Contains(r.stdout, want) {
		t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
	}
	if !strings.Contains(r.stdout, "Published g2/b ") {
		t.Errorf("g2/b was not published:\n%s", r.stdout)
	}
	refs := remoteRefs(t, bare)
	if refs["refs/heads/review/g2/b"] == "" || refs["refs/heads/review/g2/a"] != sha {
		t.Errorf("remote refs = %v, want review/g2/b pushed and review/g2/a still at %s", refs, sha)
	}

	// With every task published there is nothing left to do, which is not a failure.
	r = run(t, root, nil, "review", "approve", "--goal", "g2")
	if r.code != ExitOK || r.stderr != "" || strings.Count(r.stdout, "; skipped\n") != 2 {
		t.Errorf("approve --goal of a published goal: %+v", r)
	}
}

func TestApproveGoalExitsOneWhenAnotherTaskFailsBesideSkippedOne(t *testing.T) {
	t.Parallel()
	root, bare, sha := pubSkipRepo(t)
	s := openTestStore(t, root)
	bID, _ := runningAttempt(t, s, "g2/b")
	startWorker(t, s, bID)

	r := run(t, root, nil, "review", "approve", "--goal", "g2")
	if r.code != ExitError || !strings.Contains(r.stderr, "g2/b") {
		t.Fatalf("approve --goal with a busy task: %+v", r)
	}
	if want := "g2/a: already published at " + strx.ShortN(sha, 10) + "; skipped\n"; !strings.Contains(r.stdout, want) {
		t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
	}
	if ref := remoteRefs(t, bare)["refs/heads/review/g2/b"]; ref != "" {
		t.Errorf("busy g2/b was pushed at %s", ref)
	}
}

func TestApproveSingleAlreadyPublishedTaskIsRefused(t *testing.T) {
	t.Parallel()
	root, bare, sha := pubSkipRepo(t)

	r := run(t, root, nil, "review", "approve", "g2/a")
	want := "task g2/a is already published at " + sha[:8] + " with no new changes; nothing to publish"
	if r.code != ExitError || !strings.Contains(r.stderr, want) {
		t.Fatalf("approve published task: %+v", r)
	}
	if strings.Contains(r.stdout, "skipped") {
		t.Errorf("single-task approve reported a skip:\n%s", r.stdout)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g2/a"]; got != sha {
		t.Errorf("review/g2/a moved from %s to %s", sha, got)
	}
}
