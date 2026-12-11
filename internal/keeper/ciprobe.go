package keeper

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/integrate"
)

// CIProbeMerge is the combined state a CI probe pushes: every ready task of a goal merged
// onto the remote base branch tip in dependency order.
type CIProbeMerge struct {
	SHA   string   // the merged commit
	Base  string   // the remote base branch tip it was built on
	Tasks []string // the merged tasks, in merge order
}

// CIProbeCommit builds the state the combined check builds for o.Goal (every ready task
// merged onto the fetched remote base branch, dependencies first) in a throwaway worktree
// and returns its commit. The caller fetches the remote first. home is the user's home for
// the default worktree root; "" means o.Pipeline's, or os.UserHomeDir. A merge conflict is
// an error naming the conflicting tasks; nothing is claimed or recorded.
func CIProbeCommit(ctx context.Context, o Options, home string) (res CIProbeMerge, err error) {
	if o.Goal == "" {
		return res, errors.New("CI probe: no goal given; this is a bug in mill")
	}
	ready, err := readyBranches(ctx, o, nil)
	if err != nil {
		return res, fmt.Errorf("CI probe: %w", err)
	}
	if len(ready) == 0 {
		return res, fmt.Errorf("CI probe: goal %s has no verified or published task whose gate ran at its head; run `mill run %s` first", o.Goal, o.Goal)
	}
	// readyBranches lists the tasks in plan order, which puts dependencies first.
	upstream := o.Cfg.Remote + "/" + o.Cfg.BaseBranch
	base, err := gitx.RevParse(ctx, o.Paths.Root, "refs/remotes/"+upstream)
	if err != nil {
		return res, fmt.Errorf("CI probe: remote %s has no branch %s: %w", o.Cfg.Remote, o.Cfg.BaseBranch, err)
	}
	if home == "" && o.Pipeline != nil {
		home = o.Pipeline.Home
	}
	if home == "" {
		if home, err = os.UserHomeDir(); err != nil {
			return res, fmt.Errorf("CI probe: no home directory for the default worktree root; set worktree_root: %w", err)
		}
	}
	wt, err := integrate.Add(ctx, o.Paths.Root, o.Cfg.Worktrees(o.Paths.Root, home), ".ci-probe-", base, nil)
	if err != nil {
		return res, fmt.Errorf("CI probe: %w", err)
	}
	defer func() {
		if cerr := wt.Remove(ctx); cerr != nil {
			err = errors.Join(err, fmt.Errorf("CI probe: %w", cerr))
		}
	}()
	merges := make([]integrate.Branch, 0, len(ready))
	for _, b := range ready {
		merges = append(merges, combinedMerge(b))
	}
	conflict, err := wt.MergeAll(ctx, merges)
	if err != nil {
		return res, fmt.Errorf("CI probe: merge into the throwaway worktree: %w", err)
	}
	if conflict != nil {
		b := ready[conflict.Index]
		return res, fmt.Errorf("CI probe: %s (%s) conflicts in %s with %s merged before it onto %s (%s); nothing was pushed or published. Rebase or fix %s and run the probe again",
			b.task.ID, b.br.Name, strings.Join(conflict.Files, ", "), strings.Join(branchIDs(ready[:conflict.Index]), ", "),
			upstream, claimwork.Short(base), b.task.ID)
	}
	sha, err := gitx.RevParse(ctx, wt.Dir(), "HEAD")
	if err != nil {
		return res, fmt.Errorf("CI probe: read the merged commit: %w", err)
	}
	return CIProbeMerge{SHA: sha, Base: base, Tasks: branchIDs(ready)}, nil
}

// combinedMerge is how the combined check and the CI probe merge a ready branch.
func combinedMerge(b readyBranch) integrate.Branch {
	return integrate.Branch{Ref: b.br.HeadSHA, Message: fmt.Sprintf("mill: combined check merges %s (%s)", b.br.Name, b.task.ID)}
}
