package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/mergewatch"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/tui"
	"github.com/msidorkevich/mill/internal/waits"
	"github.com/msidorkevich/mill/internal/waves"
)

// runTUI opens the interactive terminal UI over the shared store, unscoped: the Goals, Tasks
// and Needs you dashboard of every repository. It starts in the repository of env.Dir, whose
// paths and host config it uses for items without a recorded repository. Needs you comes from
// needs.ComputeAll (tuiNeeds), probed again on every refresh.
func runTUI(ctx context.Context, env Env, args []string) int {
	showClosed, code, ok := tuiFlags(env, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill tui: %v\n", err)
		return ExitError
	}
	paths, cfg, scoped, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	// openProject moved a legacy store into the shared one if needed; reopen it unscoped.
	if err := scoped.Close(); err != nil {
		return fail(fmt.Errorf("close the shared store: %w", err))
	}
	path, err := storePath(env, paths.Root)
	if err != nil {
		return fail(err)
	}
	s, err := store.Open(ctx, path, store.Options{Log: env.Stderr})
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	r, err := tui.NewExecRunner(paths.Root)
	if err != nil {
		return fail(err)
	}
	opts := tuiHostOptions(env, cfg.Host.Kind, cfg.Host.TmuxBin, cfg.Host.Workspace, paths.Root)
	opts.Store, opts.Paths, opts.Runner = s, paths, r
	opts.ShowClosed = showClosed
	opts.Needs = tuiNeedsEnv(env, s)
	opts.Running = tuiRunning(env, s, paths.Root, cfg)
	opts.Waits = tuiWaits(env, s, paths.Root, cfg)
	opts.Waves = tuiWaves(env, s, cfg.BaseBranch)
	opts.Planned = tuiPlanned(env, s, cfg)
	opts.AutoWatch = func(root string) (bool, error) { return tuiAutoWatch(env, root) }
	opts.BinaryStale = func() (bool, error) { return tuiBinaryStale(paths.Root) }
	opts.MissingHookEnv = tuiMissingHookEnv(env)
	opts.SchemaCheck = s.CheckSchema
	m := tui.New(opts)
	p := tea.NewProgram(m, tea.WithAltScreen(), tea.WithContext(ctx), tea.WithOutput(env.Stdout))
	final, err := p.Run()
	return tuiExitCode(final, err, env.Stderr)
}

// tuiExitCode maps the end of the dashboard program to the exit code of `mill tui`: a program
// error is ExitError, a dashboard stopped on a newer database schema (tui.Model.Fatal) prints
// `mill tui: <message>` and is ExitSchemaNewer, and any other end is ExitOK.
func tuiExitCode(final tea.Model, runErr error, stderr io.Writer) int {
	if runErr != nil {
		fmt.Fprintf(stderr, "mill tui: the terminal UI stopped: %v\n", runErr)
		return ExitError
	}
	if fm, ok := final.(*tui.Model); ok && fm.Fatal() != nil {
		fmt.Fprintf(stderr, "mill tui: %v\n", fm.Fatal())
		if errors.Is(fm.Fatal(), store.ErrSchemaNewer) {
			return ExitSchemaNewer
		}
		return ExitError
	}
	return ExitOK
}

// tuiBinaryStale compares the running executable (resolved through symlinks) with
// <root>/bin/mill.
func tuiBinaryStale(root string) (bool, error) {
	exe, err := os.Executable()
	if err != nil {
		return false, fmt.Errorf("find the running mill: %w", err)
	}
	if exe, err = filepath.EvalSymlinks(exe); err != nil {
		return false, fmt.Errorf("resolve the running mill: %w", err)
	}
	return binaryStale(exe, filepath.Join(root, "bin", "mill"))
}

// binaryStale reports whether the file at bin is newer than the one at exe. A missing bin is
// not stale; any other stat error is returned.
func binaryStale(exe, bin string) (bool, error) {
	ei, err := os.Stat(exe)
	if err != nil {
		return false, fmt.Errorf("stat the running mill %s: %w", exe, err)
	}
	bi, err := os.Stat(bin)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("stat %s: %w", bin, err)
	}
	return bi.ModTime().After(ei.ModTime()), nil
}

// tuiFlags parses the flags of `mill tui`. --all sets showClosed: the Goals pane lists the
// landed and dropped goals too. ok is false when the command must return code (-h or bad flags).
func tuiFlags(env Env, args []string) (showClosed bool, code int, ok bool) {
	fs := newFlags(env, "tui")
	all := fs.Bool("all", false, "include landed and dropped goals in the Goals pane")
	if code, ok := parse(fs, args); !ok {
		return false, code, false
	}
	return *all, ExitOK, true
}

// tuiNeeds lists the Needs-you items of every repository in s (an unscoped store), each with
// its own config and run lock. A repository whose root is gone is left out: the Goals pane
// still lists its goals and an action on them says the root is gone. A repository whose config
// cannot be read fails the listing, naming it. The notes PRs of a repository are refreshed
// through its status hook first when the stored list is older than its merge_check_interval
// (or was never stored); a refresh that fails fails the listing, naming the repository.
func tuiNeeds(s *store.Store) func(ctx context.Context) ([]needs.Item, error) {
	return tuiNeedsEnv(Env{Stderr: io.Discard}, s)
}

// tuiNeedsEnv is tuiNeeds with the invocation env, so config warnings reach its stderr.
func tuiNeedsEnv(env Env, s *store.Store) func(ctx context.Context) ([]needs.Item, error) {
	return func(ctx context.Context) ([]needs.Item, error) {
		items, err := needs.ComputeAll(ctx, s, func(r store.Repo) (needs.Options, error) {
			if _, err := os.Stat(r.Root); errors.Is(err, os.ErrNotExist) {
				return needs.Options{}, needs.ErrSkipRepo
			}
			paths := project.PathsAt(r.Root)
			cfg, err := loadConfig(env, paths.Config)
			if err != nil {
				return needs.Options{}, fmt.Errorf("repository %s: read %s: %w; run `mill init` there or fix the config", r.Root, paths.Config, err)
			}
			if err := tuiRefreshNotes(ctx, env, s, paths, cfg); err != nil {
				return needs.Options{}, fmt.Errorf("repository %s: %w; fix the status hook in %s (or its needs_branches) and the listing retries on the next refresh", r.Root, err, paths.Config)
			}
			opts, err := needsOptions(ctx, env, s, paths, cfg)
			if err != nil {
				return opts, fmt.Errorf("repository %s: %w", r.Root, err)
			}
			return opts, nil
		})
		// The TUI's Needs you pane counts every item it gets: leave out the informational ones,
		// except the waiting merge items, which the dashboard shows on the Tasks pane rows.
		return slices.DeleteFunc(items, func(it needs.Item) bool { return it.Info && it.Kind != needs.KindMerge }), err
	}
}

// tuiRunning is tui.Options.Running of `mill tui`: the Running now rows of the shared store s
// (nowrun.Rows), with the runningOptions of the repository at root, whose config is cfg.
func tuiRunning(env Env, s *store.Store, root string, cfg config.Config) func(ctx context.Context) ([]nowrun.Row, error) {
	return func(ctx context.Context) ([]nowrun.Row, error) {
		return nowrun.Rows(ctx, s, runningOptions(s, root, cfg, env.now))
	}
}

// tuiWaits is tui.Options.Waits of `mill tui`: the waits of the shared store s (waits.All) by
// task id, with the waitOptions of the repository at root, whose config is cfg.
func tuiWaits(env Env, s *store.Store, root string, cfg config.Config) func(ctx context.Context) (map[string]waits.TaskWait, error) {
	return func(ctx context.Context) (map[string]waits.TaskWait, error) {
		ws, err := waits.All(ctx, s, waitOptions(s, root, cfg, env.now))
		if err != nil {
			return nil, err
		}
		byID := make(map[string]waits.TaskWait, len(ws))
		for _, w := range ws {
			byID[w.TaskID] = w
		}
		return byID, nil
	}
}

// tuiRefreshNotes refreshes the notes PRs of the repository at paths when the stored list is
// older than cfg.MergeCheckInterval or was never stored.
func tuiRefreshNotes(ctx context.Context, env Env, s *store.Store, paths project.Paths, cfg config.Config) error {
	_, at, ok, err := s.NotesPRs(ctx, paths.Root)
	if err != nil {
		return err
	}
	if ok && env.now().Sub(at) < cfg.MergeCheckInterval.Duration {
		return nil
	}
	return mergewatch.RefreshNotes(ctx, mergewatch.Options{Store: s, Cfg: cfg, Paths: paths, Now: env.now})
}

// tuiFullReadMin is tui.Options.FullReadMin of `mill tui`: while the store keeps changing,
// the dashboard reads it in full at most every 3s.
const tuiFullReadMin = 3 * time.Second

// tuiHostOptions returns the tui.Options that depend on the environment and the host config,
// and the full read limit.
// The TUI starts no agents itself, so a host that cannot be selected does not stop it: the
// error goes to HostErr and HostKind stays empty.
func tuiHostOptions(env Env, kind, tmuxBin, workspace, root string) tui.Options {
	opts := tui.Options{Getenv: env.getenv, LookPath: env.lookPath, TmuxBin: tmuxBin, FullReadMin: tuiFullReadMin}
	h, _, err := host.Select(kind, host.Settings{TmuxBin: tmuxBin, RepoRoot: root, Workspace: workspace}, env.getenv, env.lookPath)
	if err != nil {
		opts.HostErr = err
		return opts
	}
	opts.HostKind = h.Name()
	return opts
}

// tuiWaves computes the merge order of a goal against the base branch of its repository (the
// current one for a goal without a recorded repository).
func tuiWaves(env Env, s *store.Store, defaultBase string) func(ctx context.Context, goalID string) (waves.Doc, error) {
	return func(ctx context.Context, goalID string) (waves.Doc, error) {
		base := defaultBase
		g, err := s.GetGoal(ctx, goalID)
		if err != nil {
			return waves.Doc{}, fmt.Errorf("read goal %s: %w", goalID, err)
		}
		if g.Repo.Root != "" {
			cfg, err := loadConfig(env, project.PathsAt(g.Repo.Root).Config)
			if err != nil {
				return waves.Doc{}, fmt.Errorf("repository %s: read its config: %w; run `mill init` there or fix the config", g.Repo.Root, err)
			}
			base = cfg.BaseBranch
		}
		return waves.Compute(ctx, s, base, goalID)
	}
}

// tuiPlanned is tui.Options.Planned of `mill tui`: the planned tasks of a draft goal, with the
// model and estimate of its repository's config (defaultCfg for a goal without a repository).
func tuiPlanned(env Env, s *store.Store, defaultCfg config.Config) func(ctx context.Context, g store.Goal) ([]planview.Task, error) {
	return func(ctx context.Context, g store.Goal) ([]planview.Task, error) {
		cfg := defaultCfg
		if g.Repo.Root != "" {
			var err error
			if cfg, err = loadConfig(env, project.PathsAt(g.Repo.Root).Config); err != nil {
				return nil, fmt.Errorf("repository %s: read its config: %w; run `mill init` there or fix the config", g.Repo.Root, err)
			}
		}
		return planview.Planned(ctx, cfg, s, g)
	}
}

// tuiMissingHookEnv is tui.Options.MissingHookEnv of `mill tui`: the hook_env names of the
// repository at root that the dashboard's environment (env.getenv) does not set. A config that
// cannot be read is an error naming its path.
func tuiMissingHookEnv(env Env) func(root string) ([]string, error) {
	return func(root string) ([]string, error) {
		paths := project.PathsAt(root)
		cfg, err := loadConfig(env, paths.Config)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w; fix the config", paths.Config, err)
		}
		return hook.MissingEnv(cfg, env.getenv), nil
	}
}

// tuiAutoWatch reads auto_watch from the config of the repository at root.
func tuiAutoWatch(env Env, root string) (bool, error) {
	paths := project.PathsAt(root)
	cfg, err := loadConfig(env, paths.Config)
	if err != nil {
		return false, fmt.Errorf("read %s: %w; fix the config", paths.Config, err)
	}
	return cfg.AutoWatch, nil
}
