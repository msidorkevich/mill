package cli

import (
	"strings"
	"testing"
)

// prhApprove approves g1/a in a repo whose config is extra and returns stdout.
func prhApprove(t *testing.T, extra string) string {
	t.Helper()
	root, _ := hookRepo(t, extra)
	r := run(t, root, nil, "review", "approve", "g1/a")
	if r.code != ExitOK || r.stderr != "" {
		t.Fatalf("approve: %+v", r)
	}
	return r.stdout
}

func TestReviewApproveWithPRHookOmitsOpenPullRequestHint(t *testing.T) {
	t.Parallel()
	out := prhApprove(t, "on_publish = '''echo https://example.test/pr/1'''\n")
	if !strings.Contains(out, "https://example.test/pr/1") {
		t.Errorf("stdout lacks the hook's URL:\n%s", out)
	}
	if strings.Contains(out, "Next: open a pull request") {
		t.Errorf("stdout has the open-a-pull-request hint despite the hook's PR URL:\n%s", out)
	}
}

func TestReviewApproveWithoutHookPrintsOpenPullRequestHint(t *testing.T) {
	t.Parallel()
	out := prhApprove(t, "# no hooks\n")
	if !strings.Contains(out, "\nNext: open a pull request from ") {
		t.Errorf("stdout lacks the open-a-pull-request hint:\n%s", out)
	}
}
