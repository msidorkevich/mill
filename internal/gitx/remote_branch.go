package gitx

import (
	"context"
	"fmt"
)

// MissingRemoteBranchError says a remote has no branch: refs/remotes/<Remote>/<Branch> does not
// resolve. Err is the underlying cause, when there is one.
type MissingRemoteBranchError struct {
	Remote, Branch string
	Err            error
}

func (e *MissingRemoteBranchError) Error() string {
	s := fmt.Sprintf("remote %s has no branch %s", e.Remote, e.Branch)
	if e.Err != nil {
		s += ": " + e.Err.Error()
	}
	return s
}

func (e *MissingRemoteBranchError) Unwrap() error { return e.Err }

// CheckRemoteTrackingBranch returns nil when refs/remotes/<remote>/<branch> resolves in dir, a
// *MissingRemoteBranchError when it does not, and a plain error when git cannot run.
func CheckRemoteTrackingBranch(ctx context.Context, dir, remote, branch string) error {
	ref := "refs/remotes/" + remote + "/" + branch
	_, code, err := runExit(ctx, dir, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return fmt.Errorf("check that remote %s has branch %s: %w; fix the repository or git and retry", remote, branch, err)
	}
	if code != 0 {
		return &MissingRemoteBranchError{Remote: remote, Branch: branch}
	}
	return nil
}
