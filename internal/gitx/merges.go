package gitx

import (
	"context"
	"fmt"
	"strings"
)

// Commit is a commit with its parents, first parent first.
type Commit struct {
	SHA     string
	Parents []string
}

// FetchRemoteCommit makes sure commit sha, last seen at refs/heads/<branch> on remote, is in
// the local object store: when it is missing it fetches the branch (without updating any ref
// or FETCH_HEAD). It fails when the commit is still missing afterwards, for example because
// the branch moved again.
func FetchRemoteCommit(ctx context.Context, dir, remote, branch, sha string) error {
	if remote == "" || strings.HasPrefix(remote, "-") || sha == "" || strings.HasPrefix(sha, "-") {
		return fmt.Errorf("fetch %q from remote %q: invalid remote or sha", sha, remote)
	}
	if _, err := Run(ctx, dir, "cat-file", "-e", sha+"^{commit}"); err == nil {
		return nil
	}
	if err := withGitLock(ctx, dir, func() error {
		_, err := runNetwork(ctx, dir, remote, "fetch", "--quiet", "--no-write-fetch-head", "--refmap=", remote, "refs/heads/"+branch)
		return err
	}); err != nil {
		return err
	}
	if _, err := Run(ctx, dir, "cat-file", "-e", sha+"^{commit}"); err != nil {
		return fmt.Errorf("commit %s of %s on %s is not available after fetching it (the branch may have moved again); run the cleanup again: %w", sha, branch, remote, err)
	}
	return nil
}

// FirstParentCommits returns the commits on the first-parent chain of to that are not
// reachable from from, oldest first, each with its parents. It fails when from is not an
// ancestor of to.
func FirstParentCommits(ctx context.Context, dir, from, to string) ([]Commit, error) {
	if strings.HasPrefix(from, "-") || strings.HasPrefix(to, "-") || from == "" || to == "" {
		return nil, fmt.Errorf("list commits %q..%q: invalid revision", from, to)
	}
	anc, err := IsAncestor(ctx, dir, from, to)
	if err != nil {
		return nil, err
	}
	if !anc {
		return nil, fmt.Errorf("%s is not an ancestor of %s; cannot list the commits between them", from, to)
	}
	out, err := Run(ctx, dir, "rev-list", "--first-parent", "--reverse", "--parents", from+".."+to, "--")
	if err != nil {
		return nil, err
	}
	var cs []Commit
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		cs = append(cs, Commit{SHA: f[0], Parents: f[1:]})
	}
	return cs, nil
}
