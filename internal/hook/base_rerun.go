package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
)

// BaseRerun asks the status hook to re-run the failed CI of the base branch at headSHA. It runs
// the hook with MILL_HOOK_EVENT=rerun and the base-status document with event rerun and
// remote_url set. Only the exit status counts; stdout is ignored. It records no hook-run event,
// because the rerun belongs to no goal or task. It fails when no status hook is configured, when
// the remote has no URL, when the hook fails or times out.
func BaseRerun(ctx context.Context, r Runner, cfg config.Config, root, headSHA string) error {
	if cfg.Status == "" {
		return errors.New("the base-branch rerun needs `hooks.status`: configure a status hook (the `status` key in the config) that re-runs the failed CI of a commit")
	}
	doc := BaseStatusDocument(cfg, root, headSHA)
	doc.Event = EventRerun
	url, err := gitx.RemoteURL(ctx, root, cfg.Remote)
	if err != nil {
		return fmt.Errorf("remote %q is not configured in git, so the status hook cannot re-run the base branch CI; add it with `git remote add %s <url>` or set `remote` in the config: %w",
			cfg.Remote, cfg.Remote, err)
	}
	doc.RemoteURL = url
	stdin, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("status hook (%s): encode stdin document: %w", EventRerun, err)
	}
	env := append(host.WorkerEnv(cfg.HookEnv...), "MILL_HOOK_EVENT="+EventRerun)
	out := run(ctx, root, cfg.Status, env, stdin, cfg.HookTimeout.Duration, r.After, false)
	switch {
	case out.timedOut:
		return fmt.Errorf("status hook (%s) timed out after %s: %s; raise hook_timeout or fix the hook so it re-runs the base branch CI",
			EventRerun, cfg.HookTimeout.Duration, out.tail)
	case out.exitCode != 0:
		return fmt.Errorf("status hook (%s) failed (exit %d): %s; fix the hook so it re-runs the failed CI of the base branch",
			EventRerun, out.exitCode, out.tail)
	}
	return nil
}
