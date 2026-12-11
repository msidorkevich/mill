package gitx

import (
	"context"
	"fmt"
)

// GrepTree reports whether the fixed string text occurs in a file of rev, in the repository
// or worktree at dir. An error means git could not decide.
func GrepTree(ctx context.Context, dir, rev, text string) (bool, error) {
	_, code, err := runExit(ctx, dir, "grep", "-q", "-F", "-e", text, rev, "--")
	if err != nil {
		return false, fmt.Errorf("search %s for %q in %s: %w", rev, text, dir, err)
	}
	return code == 0, nil
}
