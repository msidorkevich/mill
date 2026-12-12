package cli

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// ciProbePoll is how often the CI probe asks the status hook again while CI is pending.
// Tests shorten it.
var ciProbePoll = 30 * time.Second

// ciProbeBranch is the remote branch the CI probe of goalID pushes.
func ciProbeBranch(goalID string) string { return gitx.ReviewPrefix + goalID + "/ci-probe" }

// errCIProbeNotGreen means the probe ran and CI was red or did not finish in time; what
// failed has been printed.
var errCIProbeNotGreen = errors.New("CI probe not green")

// ciProbe pushes every ready task of goalID merged onto the base, in dependency order, to
// review/<goal>/ci-probe, waits for the status hook to report CI on it as success or failure
// (at most ci_probe_timeout) and deletes the branch again, whatever happened. It returns nil
// when CI is green, errCIProbeNotGreen after printing why when it is red or timed out, and
// any other error when the probe could not run. Nothing is published either way.
func ciProbe(ctx context.Context, env Env, paths project.Paths, cfg config.Config, s *store.Store, goalID string) (err error) {
	if cfg.Status == "" {
		return errors.New("--ci-probe needs a status hook to read CI: set `status` in the config to a command that prints a mill/status@1 document; nothing was published")
	}
	if err := gitx.Fetch(ctx, paths.Root, cfg.Remote); err != nil {
		return fmt.Errorf("CI probe: fetch %s: %w; nothing was published", cfg.Remote, err)
	}
	m, err := keeper.CIProbeCommit(ctx, keeper.Options{Store: s, Cfg: cfg, Paths: paths, Goal: goalID}, env.Home)
	if err != nil {
		return err
	}
	branch := ciProbeBranch(goalID)
	old, exists, err := gitx.RemoteBranchSHA(ctx, paths.Root, cfg.Remote, branch)
	if err != nil {
		return fmt.Errorf("CI probe: read %s on %s: %w; nothing was published", branch, cfg.Remote, err)
	}
	if !exists {
		old = ""
	}
	defer ciProbeDelete(ctx, env, paths.Root, cfg.Remote, branch, m.SHA)
	if err := gitx.PushReview(ctx, paths.Root, cfg.Remote, m.SHA, branch, old); err != nil {
		return fmt.Errorf("CI probe: push %s to %s: %w; nothing was published", branch, cfg.Remote, err)
	}
	fmt.Fprintf(env.Stdout, "CI probe: pushed %s (%d task(s) merged onto %s/%s) at %s; waiting for CI (at most %s)\n",
		branch, len(m.Tasks), cfg.Remote, cfg.BaseBranch, strx.ShortN(m.SHA, 10), cfg.CIProbeTimeout)

	r := hook.Runner{Store: s, Cfg: cfg, Root: paths.Root}
	deadline := time.Now().Add(cfg.CIProbeTimeout.Duration)
	for {
		st, err := hook.RunStatusProbe(ctx, r, goalID, branch, m.SHA)
		if err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("CI probe interrupted: %w; nothing was published", ctx.Err())
			}
			return fmt.Errorf("CI probe: %w; nothing was published", err)
		}
		switch st.State {
		case "success":
			fmt.Fprintf(env.Stdout, "CI probe green at %s\n", strx.ShortN(m.SHA, 10))
			return nil
		case "failure":
			fmt.Fprintf(env.Stdout, "CI probe red at %s\n", strx.ShortN(m.SHA, 10))
			if st.URL != "" {
				fmt.Fprintf(env.Stdout, "  url    %s\n", st.URL)
			}
			failing := cistatus.FailingChecks(cistatus.Record{Checks: st.Checks})
			if len(failing) == 0 {
				fmt.Fprintln(env.Stdout, "  the status hook named no failing check")
			} else {
				fmt.Fprintln(env.Stdout, "  failing checks:")
			}
			for _, c := range failing {
				line := "  " + c.Name + "  " + c.State
				if c.URL != "" {
					line += "  " + c.URL
				}
				fmt.Fprintln(env.Stdout, line)
			}
			fmt.Fprintf(env.Stderr, "mill review approve: CI is red on the tasks of %s merged together; nothing was published. Fix the failing checks and run `mill review approve --goal %s --ci-probe` again\n",
				goalID, goalID)
			return errCIProbeNotGreen
		}
		// pending and none: CI has not decided yet.
		left := time.Until(deadline)
		if left <= 0 {
			fmt.Fprintf(env.Stdout, "CI probe timed out after %s at %s (CI still %s)\n", cfg.CIProbeTimeout, strx.ShortN(m.SHA, 10), st.State)
			fmt.Fprintf(env.Stderr, "mill review approve: CI did not report success or failure on %s within ci_probe_timeout (%s); nothing was published. Raise ci_probe_timeout or run the probe again\n",
				branch, cfg.CIProbeTimeout)
			return errCIProbeNotGreen
		}
		select {
		case <-ctx.Done():
			return fmt.Errorf("CI probe interrupted: %w; nothing was published", ctx.Err())
		case <-time.After(min(ciProbePoll, left)):
		}
	}
}

// ciProbeDelete deletes the probe branch from remote when it is still at sha, even when ctx
// is done. A failure is reported on stderr with the command to run by hand.
func ciProbeDelete(ctx context.Context, env Env, root, remote, branch, sha string) {
	ctx = context.WithoutCancel(ctx)
	at, ok, err := gitx.RemoteBranchSHA(ctx, root, remote, branch)
	if err == nil && (!ok || at != sha) {
		return // never pushed, or no longer ours
	}
	if err == nil {
		err = gitx.DeleteReview(ctx, root, remote, branch, sha)
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill review approve: could not delete the CI probe branch %s on %s: %v; delete it by hand with `git push %s --delete %s`\n",
			branch, remote, err, remote, branch)
	}
}
