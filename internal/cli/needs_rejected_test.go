package cli

import (
	"strings"
	"testing"
)

func TestNeedsNamesReviewReopenForRejectedTask(t *testing.T) {
	t.Parallel()
	root := reopenRejected(t)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || !strings.Contains(r.stdout, "mill review reopen g1/a") || strings.Contains(r.stdout, "--retry-blocked") {
		t.Fatalf("needs: %+v\nwant `mill review reopen g1/a` and no --retry-blocked", r)
	}
}
