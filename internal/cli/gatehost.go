package cli

import (
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
)

// selectGateHost returns the host configured by host.kind, which runs the gates of a sync
// or a rebase restore. Unlike newPipelineAllow it builds no runners: those commands run no
// agents.
func selectGateHost(env Env, paths project.Paths, cfg config.Config) (host.Host, error) {
	h, _, err := host.Select(cfg.Host.Kind, host.Settings{
		TmuxBin: cfg.Host.TmuxBin, KeepFailed: cfg.Host.KeepFailed.Duration, RepoRoot: paths.Root, Out: env.Stderr,
		Workspace: cfg.Host.Workspace,
	}, env.getenv, env.lookPath)
	return h, err
}
