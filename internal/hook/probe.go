package hook

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/skiptest"
)

// BuildStatusProbe assembles the status document for a CI probe branch of goalID: a branch
// pushed only to run CI, with no task and no PR. headSHA is the branch's pushed head.
func BuildStatusProbe(ctx context.Context, cfg config.Config, root, goalID, branch, headSHA string) (Document, error) {
	if branch == "" || headSHA == "" {
		return Document{}, fmt.Errorf("build the CI probe status document of goal %s: the probe branch (%q) and its head (%q) must both be set",
			goalID, branch, headSHA)
	}
	remoteURL, err := gitx.RemoteURL(ctx, root, cfg.Remote)
	if err != nil {
		return Document{}, fmt.Errorf("remote %q is not configured in git; add it with `git remote add %s <url>` or set `remote` in the config: %w",
			cfg.Remote, cfg.Remote, err)
	}
	return Document{
		Schema: Schema, Event: EventStatus, GoalID: goalID,
		ReviewBranch: branch, BaseBranch: cfg.BaseBranch, HeadSHA: headSHA,
		Remote: cfg.Remote, RemoteURL: remoteURL, StackPosition: 1,
		SkippedTests: []skiptest.Skip{}, MergeFirst: []MergeFirst{}, CIProbe: true,
	}, nil
}

// RunStatusProbe runs the configured status hook for the CI probe branch of goalID at
// headSHA and returns the mill/status@1 document it printed. It fails when no status hook
// is configured, when the hook fails, or when it prints no valid status.
func RunStatusProbe(ctx context.Context, r Runner, goalID, branch, headSHA string) (Status, error) {
	if r.Cfg.Status == "" {
		return Status{}, errors.New("the CI probe needs `hooks.status`: configure a status hook (the `status` key in the config) that prints a mill/status@1 document")
	}
	doc, err := BuildStatusProbe(ctx, r.Cfg, r.Root, goalID, branch, headSHA)
	if err != nil {
		return Status{}, err
	}
	res, err := r.Run(ctx, EventStatus, goalID, "", doc)
	if err != nil {
		return Status{}, fmt.Errorf("status hook for CI probe branch %s: %w", branch, err)
	}
	switch {
	case res.TimedOut:
		return Status{}, fmt.Errorf("status hook for CI probe branch %s timed out after %s: %s; raise hook_timeout or fix the hook",
			branch, r.Cfg.HookTimeout.Duration, res.Tail)
	case res.ExitCode != 0:
		return Status{}, fmt.Errorf("status hook for CI probe branch %s failed (exit %d): %s; fix the hook and run the probe again",
			branch, res.ExitCode, res.Tail)
	case res.statusErr != nil:
		return Status{}, fmt.Errorf("status hook for CI probe branch %s printed no valid %s document: %w; fix the hook to print one on stdout",
			branch, StatusSchema, res.statusErr)
	case res.Status == nil:
		return Status{}, fmt.Errorf("status hook for CI probe branch %s reported no status; fix the hook to print a %s document on stdout",
			branch, StatusSchema)
	}
	return *res.Status, nil
}
