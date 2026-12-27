package cli

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/notify"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// readOnlyCommands are the commands that change no task, goal or plan: they run no on_event
// delivery.
var readOnlyCommands = []string{"doctor", "needs", "events", "watch", "stats", "backup", "version", "help"}

// readOnlySubcommands are the subcommands that only show or list, under any command.
var readOnlySubcommands = []string{"show", "list", "graph", "waves"}

// changesState reports whether the command line args (without the program name) names a
// command that can change state, so on_event delivery runs after it.
func changesState(args []string) bool {
	if len(args) == 0 || slices.Contains(readOnlyCommands, args[0]) {
		return false
	}
	if args[0] == "review" && (len(args) == 1 || strings.HasPrefix(args[1], "-")) {
		return false // the review list
	}
	if len(args) > 1 && slices.Contains(readOnlySubcommands, args[1]) {
		return false
	}
	return !slices.ContainsFunc(args[1:], func(a string) bool { return a == "-h" || a == "--help" })
}

// deliverAfter runs on_event delivery after the command args returned code, when the command
// can change state, and returns the command's exit code. A failure is printed with what to do
// next; it turns a successful command's exit code into ExitError only when the store failed.
func deliverAfter(ctx context.Context, env Env, args []string, code int) int {
	if code == ExitUsage || !changesState(args) || ctx.Err() != nil {
		return code
	}
	paths, err := project.FindContext(ctx, env.Dir)
	if err != nil {
		return code // no repository: nothing to deliver to
	}
	cfg, err := loadConfig(env, paths.Config)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: deliver on_event: read %s: %v; fix the config, then run any mill command to deliver the pending events\n", args[0], paths.Config, err)
		return code
	}
	s, err := openStore(ctx, env, paths, cfg)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: deliver on_event: open the store: %v; fix the cause, then run any mill command to deliver the pending events\n", args[0], err)
		return storeFailed(code)
	}
	err = deliverEvents(ctx, env, s, paths, cfg)
	if closeErr := s.Close(); closeErr != nil && err == nil {
		err = fmt.Errorf("close the store: %w", closeErr)
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: deliver on_event: %v; fix the cause, then run any mill command to deliver the pending events\n", args[0], err)
		return storeFailed(code)
	}
	return code
}

// storeFailed is the exit code of a command that returned code when on_event delivery failed
// on the store: ExitError for a command that otherwise succeeded.
func storeFailed(code int) int {
	if code == ExitOK {
		return ExitError
	}
	return code
}

// deliverEvents delivers the pending on_event events of the repository at paths.Root through
// s. Its error covers store failures and failures to list the Needs-you items; a failing hook
// is recorded and reported on env.Stderr.
func deliverEvents(ctx context.Context, env Env, s *store.Store, paths project.Paths, cfg config.Config) error {
	nopts, err := needsOptions(ctx, env, s, paths, cfg)
	if err != nil {
		return err
	}
	if cfg.OnEvent != "" && nopts.DeadRun != nil {
		if err := recordRunDied(ctx, s, paths.Root, nopts.DeadRun); err != nil {
			return err
		}
	}
	return notify.Deliver(ctx, s, cfg, paths.Root, notify.Options{Stderr: env.Stderr, Now: env.Now, Needs: nopts})
}

// deliverPass delivers the pending on_event events after a watch pass of the command name
// ("mill run", "mill keep") through s, reading the config afresh. A failure is printed with what
// to do next; the watch goes on.
func deliverPass(ctx context.Context, env Env, s *store.Store, root, name string) {
	paths := project.PathsAt(root)
	cfg, err := loadConfig(env, paths.Config)
	if err == nil {
		err = deliverEvents(ctx, env, s, paths, cfg)
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(env.Stderr, "%s: deliver on_event: %v; the watch goes on and the next pass retries, fix the cause if it repeats\n", name, err)
	}
}

// recordRunDied records the death of d once per goal it covered: for a run of every goal, once
// per goal of the repository with unfinished work. A goal that already has the run's event is
// left alone.
func recordRunDied(ctx context.Context, s *store.Store, root string, d *needs.DeadRun) error {
	if d.RunID == "" {
		return nil // an old lock file names no run: nothing identifies the death
	}
	goals := d.Goals
	if goals == nil {
		all, err := s.ListGoals(ctx)
		if err != nil {
			return fmt.Errorf("list the goals of %s to record the dead run %s: %w; check that the mill database is readable and retry", root, d.RunID, err)
		}
		for _, g := range all {
			if g.Status != store.GoalDraft && g.Status != store.GoalDone && g.Status != store.GoalLanded {
				goals = append(goals, g.ID)
			}
		}
	}
	data := store.RunDiedData{RunID: d.RunID, PID: d.PID, Goals: goals, StoppedAt: d.StoppedAt.UTC().Format(time.RFC3339),
		Log: d.Log, LogTail: d.LogTail}
	if data.Goals == nil {
		data.Goals = []string{}
	}
	if data.LogTail == nil {
		data.LogTail = []string{}
	}
	for _, id := range goals {
		if _, err := s.RecordRunDied(ctx, id, data); err != nil {
			return err
		}
	}
	return nil
}
