package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rprRefuseHook refuses every push to a review branch as a protected branch would (a permanent
// refusal: one try); the forge's own pushes to main pass.
const rprRefuseHook = `#!/bin/sh
while read old new ref; do
  case "$ref" in
  refs/heads/review/*) echo "protected branch hook declined" >&2; exit 1 ;;
  esac
done
`

// rprRefused is a repo whose published g2/b (stacked on g2/a) the keeper restacked onto main
// after g2/a landed, and whose re-publish the forge refused. It returns the head the gate
// verified, which the block keeps.
func rprRefused(t *testing.T) (root, bare string, s *store.Store, verified string) {
	t.Helper()
	root, bare = chainPublished(t, true)
	mergeReview(t, forge(t, bare), "g2/a")
	hook := filepath.Join(bare, "hooks", "pre-receive")
	testenv.WriteExecutable(t, hook, []byte(rprRefuseHook))

	r := groupBRun(t, root, "keep")
	s = openTestStore(t, root)
	tk := rpbTask(t, s, "g2/b")
	if tk.Status != store.TaskBlocked || tk.PublishBlocked <= 0 {
		t.Fatalf("g2/b = %s, publish block %d: %q\n%s%s", tk.Status, tk.PublishBlocked, tk.Reason, r.stdout, r.stderr)
	}
	// Its publish used up the approval: the published attempt, its latest, is the approved one.
	latest, err := s.MaxAttemptN(context.Background(), "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	if tk.PublishBlocked != latest {
		t.Errorf("publish block at attempt %d, want the published attempt %d", tk.PublishBlocked, latest)
	}
	if !strings.Contains(tk.Reason, "push refused by the forge after 1 try") || !strings.Contains(tk.Reason, "protected branch hook declined") {
		t.Errorf("block reason does not name the refusal and its tries: %q", tk.Reason)
	}
	if tk.RestackBlockedFrom != "" {
		t.Errorf("g2/b is a restack block (from %s), want a publish block", tk.RestackBlockedFrom)
	}
	br, err := s.GetBranch(context.Background(), "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	if br.Base != "main" {
		t.Fatalf("g2/b was not restacked onto main: base %q", br.Base)
	}
	if err := os.Remove(hook); err != nil {
		t.Fatal(err)
	}
	return root, bare, s, br.HeadSHA
}

// rprAssertRepublished checks that g2/b is published at a commit with the verified tree and that
// its implementer ran only once in all.
func rprAssertRepublished(t *testing.T, root, bare string, s *store.Store, verified string, r result) {
	t.Helper()
	tk := rpbTask(t, s, "g2/b")
	if tk.Status != store.TaskPublished || tk.PublishBlocked != 0 {
		t.Fatalf("g2/b = %s, publish block %d: %q\n%s%s", tk.Status, tk.PublishBlocked, tk.Reason, r.stdout, r.stderr)
	}
	ref := remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef("g2/b")]
	br, err := s.GetBranch(context.Background(), "g2/b")
	if err != nil {
		t.Fatal(err)
	}
	if ref == "" || ref != br.PublishedSHA {
		t.Fatalf("remote review ref %q, published %q", ref, br.PublishedSHA)
	}
	if got, want := gitC(t, bare, "rev-parse", ref+"^{tree}"), gitC(t, root, "rev-parse", verified+"^{tree}"); got != want {
		t.Errorf("published tree %s, want the verified tree %s", got, want)
	}
	if n := rebaseResolveRoles(t, s, "g2/b"); n["implementer"] != 1 {
		t.Errorf("attempts by role = %v, want one implementer attempt in all", n)
	}
}

func TestRetryPushRefusedTaskRetryRepublishesTheVerifiedHead(t *testing.T) {
	t.Parallel()
	root, bare, s, verified := rprRefused(t)
	r := taskRetryThenRun(t, root, "g2/b")
	if r.code != ExitOK {
		t.Errorf("task retry: %+v", r)
	}
	rprAssertRepublished(t, root, bare, s, verified, r)
}

func TestRetryPushRefusedRunRetryBlockedRepublishesTheVerifiedHead(t *testing.T) {
	t.Parallel()
	root, bare, s, verified := rprRefused(t)
	r := groupBRun(t, root, "run", "g2", "--retry-blocked")
	if r.code != ExitOK {
		t.Errorf("run --retry-blocked: %+v", r)
	}
	rprAssertRepublished(t, root, bare, s, verified, r)
}
