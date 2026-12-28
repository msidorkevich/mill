package gitx

import (
	"context"
	"errors"
	"fmt"
	"testing"
)

func TestPushRefusalRetryableForServerSideReject(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want bool
	}{
		{"finding 324 commit_refs_rules", errors.New("To github.com:o/r.git\n ! [remote rejected] review/x -> review/x (fatal error in commit_refs_rules)\nerror: failed to push some refs"), true},
		{"internal server error reason", errors.New("! [remote rejected] a -> a (internal server error)"), true},
		{"remote line try again", errors.New("remote: Something went wrong, please try again\n ! [remote rejected] a -> a (failed)"), true},
		{"http 502", errors.New("fatal: unable to access 'https://x/r.git/': The requested URL returned error: 502"), true},
		{"http 503 text", errors.New("error: RPC failed; HTTP 503 curl 22"), true},
		{"connection reset", errors.New("fatal: unable to access: Connection reset by peer"), true},
		{"early eof", errors.New("fatal: the remote end hung up unexpectedly\nfatal: early EOF"), true},
		{"unexpected disconnect", errors.New("error: unexpected disconnect while reading sideband packet"), true},
		{"rpc failed", errors.New("error: RPC failed; curl 55 Send failure"), true},
		{"unavailable", errors.New("! [remote rejected] a -> a (service unavailable)"), true},
		{"protected branch", errors.New("remote: error: GH006: Protected branch update failed\n ! [remote rejected] main -> main (protected branch hook declined)"), false},
		{"workflow permission", errors.New("! [remote rejected] a -> a (refusing to allow an OAuth App to create or update workflow `.github/workflows/x.yml` without `workflow` scope)"), false},
		{"non-fast-forward", errors.New(" ! [rejected] a -> a (non-fast-forward)"), false},
		{"fetch first", errors.New(" ! [rejected] a -> a (fetch first)"), false},
		{"stale lease", errors.New(" ! [rejected] a -> a (stale info)"), false},
		{"permission denied", errors.New("git@github.com: Permission denied (publickey)."), false},
		{"http 403", errors.New("fatal: unable to access: The requested URL returned error: 403"), false},
		{"nil", nil, false},
		{"canceled", context.Canceled, false},
		{"wrapped canceled", fmt.Errorf("git push: %w", context.Canceled), false},
		{"network timeout expiry", fmt.Errorf("git push timed out after 5m0s: %w", context.DeadlineExceeded), false},
		{"unknown text", errors.New("something odd"), false},
		{"permanent and transient", errors.New("remote: GH006 protected branch\n ! [remote rejected] a -> a (internal server error, try again)"), false},
		{"403 and 5xx", errors.New("error: RPC failed; HTTP 403; also returned error: 502"), false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := PushRetryable(c.err); got != c.want {
				t.Fatalf("PushRetryable(%v) = %v, want %v", c.err, got, c.want)
			}
		})
	}
}
