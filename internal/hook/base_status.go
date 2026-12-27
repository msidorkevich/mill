package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/skiptest"
)

// BaseStatusDocument is the document of a base-status event: the status hook reads the CI
// status of the base branch at headSHA. It carries the repository fields, base_branch,
// repo_base_branch (both the configured base branch) and head_sha, and no task fields.
func BaseStatusDocument(cfg config.Config, root, headSHA string) Document {
	return Document{
		Schema: Schema, Event: EventBaseStatus,
		BaseBranch: cfg.BaseBranch, RepoBaseBranch: cfg.BaseBranch, HeadSHA: headSHA,
		Remote: cfg.Remote, StackPosition: 1,
		SkippedTests: []skiptest.Skip{}, MergeFirst: []MergeFirst{},
	}
}

// BaseStatus runs the status hook with MILL_HOOK_EVENT=base-status for the base branch at
// headSHA and returns the mill/status@1 document it printed. It fails when no status hook is
// configured, when the hook fails, times out, or prints no valid status: it never reports
// success without a status.
func BaseStatus(ctx context.Context, r Runner, cfg config.Config, root, headSHA string) (Status, error) {
	if cfg.Status == "" {
		return Status{}, errors.New("the base-status check needs `hooks.status`: configure a status hook (the `status` key in the config) that prints a mill/status@1 document")
	}
	doc := BaseStatusDocument(cfg, root, headSHA)
	url, err := gitx.RemoteURL(ctx, root, cfg.Remote)
	if err != nil {
		return Status{}, fmt.Errorf("remote %q is not configured in git, so the status hook cannot read the base status; add it with `git remote add %s <url>` or set `remote` in the config: %w",
			cfg.Remote, cfg.Remote, err)
	}
	doc.RemoteURL = url
	stdin, err := json.Marshal(doc)
	if err != nil {
		return Status{}, fmt.Errorf("status hook (%s): encode stdin document: %w", EventBaseStatus, err)
	}
	env := append(host.WorkerEnv(cfg.HookEnv...), "MILL_HOOK_EVENT="+EventBaseStatus)
	out := run(ctx, root, cfg.Status, env, stdin, cfg.HookTimeout.Duration, r.After, true)
	switch {
	case out.timedOut:
		return Status{}, fmt.Errorf("status hook (%s) timed out after %s: %s; raise hook_timeout or fix the hook",
			EventBaseStatus, cfg.HookTimeout.Duration, out.tail)
	case out.exitCode != 0:
		return Status{}, fmt.Errorf("status hook (%s) failed (exit %d): %s; fix the hook so it prints a %s document for the base branch",
			EventBaseStatus, out.exitCode, out.tail, StatusSchema)
	}
	st, err := ParseStatus([]byte(out.stdout))
	if err != nil {
		return Status{}, fmt.Errorf("status hook (%s) printed no valid %s document: %w; fix the hook to print one on stdout",
			EventBaseStatus, StatusSchema, err)
	}
	return st, nil
}
