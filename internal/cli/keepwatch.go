package cli

import (
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// Stop reasons of a recorded keeper watch.
const (
	watchLanded      = "landed"
	watchInterrupted = "interrupted"
	watchPassFailed  = "pass failed"
)

// keepWatch records the passes of a keeper watch (`mill keep --watch`, or the watch of
// `mill run`) in the store, so other commands can show when it last ran and what it did.
// Records outlive Ctrl-C: they are written without the caller's cancellation.
type keepWatch struct {
	env   Env
	s     *store.Store
	id    int64
	name  string // "mill keep" or "mill run", for error lines
	again string // the command that starts the watch again
	root  string // the repository watched
	goal  string // the goal watched, "" for every goal
	// delivers makes each ended pass deliver the pending on_event events. A `mill keep` watch
	// delivers by default; the per-goal records of a watch of every goal, and the records of
	// `mill run` (whose watch loop delivers once per pass), do not.
	delivers bool
	// progress receives the lines of the retries after each pass; nil is env.Stdout.
	progress io.Writer
}

// startKeepWatch records that this process starts watching goal ("" for every goal) of the
// repository at root as command ("keep" or "run"). again is the command to run when a record
// fails. On failure it prints what failed and returns nil.
func startKeepWatch(ctx context.Context, env Env, s *store.Store, command, root, goal, again string) *keepWatch {
	w := &keepWatch{env: env, s: s, name: "mill " + command, again: again, root: root, goal: goal, delivers: command == "keep"}
	id, err := s.StartKeeperWatch(context.WithoutCancel(ctx), store.NewClaimer(command), root, goal, env.now())
	if err != nil {
		w.failed(err)
		return nil
	}
	w.id = id
	return w
}

// openKeepProject is openProject for a keeper pass: in `mill run` (env.liveConfig set) the
// pass takes the run's current config, asked for before each pass, instead of loading the
// file, so a broken file keeps the last good config there too.
func openKeepProject(ctx context.Context, env Env) (project.Paths, config.Config, *store.Store, error) {
	if env.liveConfig == nil {
		return openProject(ctx, env)
	}
	paths, err := project.FindContext(ctx, env.Dir)
	if err != nil {
		return paths, config.Config{}, nil, err
	}
	cfg := env.liveConfig()
	s, err := openStore(ctx, env, paths, cfg)
	if err != nil {
		return paths, cfg, nil, err
	}
	return paths, cfg, s, nil
}

// failed prints a failed record write and what to do next.
func (w *keepWatch) failed(err error) {
	fmt.Fprintf(w.env.Stderr, "%s: record the keeper watch: %v; the watch stopped, run `%s` again\n", w.name, err, w.again)
}

// passStarted records that a pass starts now; false when the record failed (it is printed).
func (w *keepWatch) passStarted(ctx context.Context) bool {
	if err := w.s.KeeperPassStarted(context.WithoutCancel(ctx), w.id, w.env.now()); err != nil {
		w.failed(err)
		return false
	}
	return true
}

// passEnded records that the pass ended at end with actions and passErr, and that the next
// pass is due at next (zero when the watch ends); false when the record failed (it is printed).
// When w delivers, it then retries the tasks whose flaky fix landed and delivers the pending
// on_event events (a failure is printed).
func (w *keepWatch) passEnded(ctx context.Context, end time.Time, actions []string, passErr error, next time.Time) bool {
	msg := ""
	if passErr != nil {
		msg = passErr.Error()
	}
	if err := w.s.KeeperPassEnded(context.WithoutCancel(ctx), w.id, end, actions, msg, next); err != nil {
		w.failed(err)
		return false
	}
	if w.delivers {
		w.retryLandedFlakyHolds(ctx)
		deliverPass(ctx, w.env, w.s, w.root, w.name)
	}
	return true
}

// retryLandedFlakyHolds retries the tasks of the watched repository whose flaky fix landed
// (see the function of the same name), after a keep pass. A failure is printed; the watch
// goes on and the next pass tries again.
func (w *keepWatch) retryLandedFlakyHolds(ctx context.Context) {
	paths := project.PathsAt(w.root)
	var cfg config.Config
	var err error
	if w.env.liveConfig != nil {
		cfg = w.env.liveConfig()
	} else {
		cfg, err = loadConfig(w.env, paths.Config)
	}
	if err == nil {
		out := w.progress
		if out == nil {
			out = w.env.Stdout
		}
		err = retryLandedFlakyHolds(ctx, w.env, w.s, cfg, paths, strings.TrimPrefix(w.name, "mill "), out)
	}
	if err != nil && ctx.Err() == nil {
		fmt.Fprintf(w.env.Stderr, "%s: retry the tasks whose flaky fix landed: %v; the watch goes on and the next pass tries again\n", w.name, err)
	}
}

// stop records that the watch stopped now for reason; false when the record failed (it is
// printed).
func (w *keepWatch) stop(ctx context.Context, reason string) bool {
	if err := w.s.StopKeeperWatch(context.WithoutCancel(ctx), w.id, w.env.now(), reason); err != nil {
		w.failed(err)
		return false
	}
	return true
}

// finish records the end of the last pass (with no next pass) and the stop for reason, and
// returns code, or ExitError when a record failed.
func (w *keepWatch) finish(ctx context.Context, actions []string, passErr error, reason string, code int) int {
	if !w.passEnded(ctx, w.env.now(), actions, passErr, time.Time{}) || !w.stop(ctx, reason) {
		return ExitError
	}
	return code
}

// stepFunc returns the function to set as keeper.Options.Step: it records the step a pass is
// in, and what it waits on, on the watch record, and clears them when the pass ends (an empty
// step); the watch's pass end (passEnded) and stop clear them too. A failed record is printed;
// the pass goes on, and the next step tries again. Safe on a nil watch (it records nothing).
func (w *keepWatch) stepFunc(ctx context.Context) func(step, waitsOn string) {
	if w == nil {
		return nil
	}
	return func(step, waitsOn string) {
		if err := w.s.SetKeeperWatchStep(context.WithoutCancel(ctx), w.id, step, waitsOn, w.env.now()); err != nil {
			fmt.Fprintf(w.env.Stderr, "%s: record the keeper step: %v; the watch goes on and the next step tries again\n", w.name, err)
		}
	}
}
