package cli

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/msidorkevich/mill/internal/blockclear"
	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// clearBlocks retries each blocked task of the repository whose clear condition holds now. A
// restack hold for a flaky gate (claimwork.FlakyHeld) is retried as before once every flake
// it is held for has a landed fix (retryLandedFlakyHolds): it is moved onto its base and gated
// again. Every other task with a recorded condition (store.BlockedWithClear) is checked with
// blockclear.Holds against the store, the run's reach probe, the remote base branch and the
// host; when it holds the task is retried with store.RetryClearedBlock and
// "<id>: retried (<what cleared it>)" is printed to out. A probe that cannot decide prints
// one line naming the task, which stays blocked. An operator block is never retried. who
// names the command in claims and printed failures. Only a failure to list the blocked tasks
// is returned.
func clearBlocks(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, who string, out io.Writer) error {
	if err := retryLandedFlakyHolds(ctx, env, s, cfg, paths, who, out); err != nil {
		return err
	}
	blocked, err := s.BlockedWithClear(ctx, paths.Root)
	if err != nil {
		return fmt.Errorf("list the blocked tasks to retry those whose condition holds: %w", err)
	}
	p := &clearBlocksProbes{ctx: ctx, env: env, s: s, cfg: cfg, paths: paths}
	for _, t := range blocked {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		br, err := s.GetBranch(ctx, t.ID)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			fmt.Fprintf(out, "%s: reading its branch to check what clears its block failed: %v; it stays blocked, run `mill task show %s`\n", t.ID, err, t.ID)
			continue
		}
		if claimwork.FlakyHeld(t, br) {
			continue // a restack hold, retried by retryLandedFlakyHolds
		}
		c := blockclear.Of(t, br)
		if !blockclear.SelfClearing(c) {
			continue
		}
		ok, err := blockclear.Holds(ctx, t.ID, c, p)
		if err != nil {
			fmt.Fprintf(out, "%s: stays blocked (%s): %v\n", t.ID, blockclear.Describe(c), err)
			continue
		}
		if !ok {
			continue
		}
		retried, err := s.RetryClearedBlock(ctx, t.ID, c)
		if err != nil {
			fmt.Fprintf(out, "%s: its block cleared (%s); the retry failed: %v; run `mill task retry %s` to try again\n",
				t.ID, blockclear.Describe(c), err, t.ID)
			continue
		}
		if retried {
			fmt.Fprintf(out, "%s: retried (%s)\n", t.ID, blockclear.Describe(c))
		}
	}
	return nil
}

// clearBlocksProbes are the real blockclear.Probes of one clearBlocks pass. The host is
// selected on the first host check.
type clearBlocksProbes struct {
	ctx   context.Context
	env   Env
	s     *store.Store
	cfg   config.Config
	paths project.Paths
	host  host.Host
}

func (p *clearBlocksProbes) TaskLanded(id string) (bool, error) {
	t, err := p.s.GetTask(p.ctx, id)
	if err != nil {
		return false, err
	}
	return t.Status == store.TaskLanded, nil
}

func (p *clearBlocksProbes) GoalLanded(id string) (bool, error) {
	g, err := p.s.GetGoal(p.ctx, id)
	if err != nil {
		return false, err
	}
	return g.Status == store.GoalLanded, nil
}

func (p *clearBlocksProbes) Reachable(ctx context.Context) error {
	return runReach(p.env, p.paths, p.cfg)(ctx)
}

func (p *clearBlocksProbes) BaseTip(ctx context.Context, _ string) (string, error) {
	sha, ok, err := gitx.RemoteBranchSHA(ctx, p.paths.Root, p.cfg.Remote, p.cfg.BaseBranch)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", fmt.Errorf("remote %s has no branch %s; check base_branch and remote in the config", p.cfg.Remote, p.cfg.BaseBranch)
	}
	return sha, nil
}

func (p *clearBlocksProbes) HostWorks(ctx context.Context) error {
	if p.host == nil {
		h, err := selectGateHost(p.env, p.paths, p.cfg)
		if err != nil {
			return fmt.Errorf("select the host: %w", err)
		}
		p.host = h
	}
	return host.Check(ctx, p.host)
}

// CIGreen reads the latest ci-status record of task from the store; it makes no network call.
func (p *clearBlocksProbes) CIGreen(ctx context.Context, task, sha string) (bool, error) {
	rec, found, err := cistatus.Latest(ctx, p.s, task)
	if err != nil {
		return false, err
	}
	return found && rec.SHA == sha && rec.State == "success", nil
}
