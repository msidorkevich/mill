package fanin

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// UnmovedParent returns the id of the first dependency of fan-in task t whose own branch is not
// yet on its own restack target, or "" when all of them are. The target is the current head of
// the dependency's own unlanded dependency (the deepest one per the goal plan when it has
// several), or the base branch tip when it has none. A branch is behind when its recorded base
// sha is not that target or the target is not an ancestor of its head. Landed dependencies
// count as moved. Nothing is fetched: the remote-tracking base branch is read as it is.
func UnmovedParent(ctx context.Context, s *store.Store, cfg config.Config, root string, t store.Task) (string, error) {
	deps, err := s.TaskDeps(ctx, t.ID)
	if err != nil {
		return "", fmt.Errorf("dependencies of %s could not be read: %w", t.ID, err)
	}
	for _, d := range deps {
		dt, err := s.GetTask(ctx, d)
		if err != nil {
			return "", fmt.Errorf("dependency %s of %s could not be read: %w", d, t.ID, err)
		}
		if dt.Status == store.TaskLanded {
			continue
		}
		db, err := s.GetBranch(ctx, d)
		if err != nil {
			return "", fmt.Errorf("dependency %s of %s has no branch: %w; run it first", d, t.ID, err)
		}
		if db.HeadSHA == "" {
			return "", fmt.Errorf("dependency %s of %s has no recorded head commit; run it first", d, t.ID)
		}
		target, err := restackTarget(ctx, s, cfg, root, d)
		if err != nil {
			return "", err
		}
		if db.BaseSHA != target {
			return d, nil
		}
		in, err := gitx.IsAncestor(ctx, root, target, db.HeadSHA)
		if err != nil {
			return "", fmt.Errorf("dependency %s of %s: cannot tell whether %.12s is in its branch: %w", d, t.ID, target, err)
		}
		if !in {
			return d, nil
		}
	}
	return "", nil
}

// restackTarget is the commit dependency d's branch is restacked onto.
func restackTarget(ctx context.Context, s *store.Store, cfg config.Config, root, d string) (string, error) {
	deps, err := s.TaskDeps(ctx, d)
	if err != nil {
		return "", fmt.Errorf("dependencies of %s could not be read: %w", d, err)
	}
	var unlanded []string
	for _, dd := range deps {
		ddt, err := s.GetTask(ctx, dd)
		if err != nil {
			return "", fmt.Errorf("dependency %s of %s could not be read: %w", dd, d, err)
		}
		if ddt.Status != store.TaskLanded {
			unlanded = append(unlanded, dd)
		}
	}
	if len(unlanded) == 0 {
		// Like baseTip: the remote-tracking branch when the remote exists, else the local branch.
		if cfg.Remote != "" {
			if _, err := gitx.RemoteURL(ctx, root, cfg.Remote); err == nil {
				ref := cfg.Remote + "/" + cfg.BaseBranch
				tip, err := gitx.RevParse(ctx, root, "refs/remotes/"+ref)
				if err != nil {
					return "", fmt.Errorf("base branch tip %s for dependency %s: %w; fetch it with `git fetch %s`", ref, d, err, cfg.Remote)
				}
				return tip, nil
			}
		}
		tip, err := gitx.RevParse(ctx, root, cfg.BaseBranch)
		if err != nil {
			return "", fmt.Errorf("base branch %q for dependency %s: %w; check base_branch in the config", cfg.BaseBranch, d, err)
		}
		return tip, nil
	}
	parent := unlanded[0]
	if len(unlanded) > 1 {
		goalID, local := store.SplitTaskID(d)
		pl, err := s.GoalGraph(ctx, goalID)
		if err != nil {
			return "", fmt.Errorf("the task graph of goal %s (dependency %s) could not be read: %w; check it with `mill goal show %s`", goalID, d, err, goalID)
		}
		best := deepestUnlanded(pl, local, func(id string) bool {
			for _, u := range unlanded {
				if u == store.TaskID(goalID, id) {
					return true
				}
			}
			return false
		})
		if best == "" {
			return "", fmt.Errorf("goal %s plan has no unlanded dependency of task %s", goalID, local)
		}
		parent = store.TaskID(goalID, best)
	}
	pb, err := s.GetBranch(ctx, parent)
	if err != nil {
		return "", fmt.Errorf("dependency %s of %s has no branch: %w; run it first", parent, d, err)
	}
	if pb.HeadSHA == "" {
		return "", fmt.Errorf("dependency %s of %s has no recorded head commit; run it first", parent, d)
	}
	return pb.HeadSHA, nil
}
