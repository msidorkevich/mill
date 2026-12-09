package cli

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// opsOrigin is where the operator action of this command came from, read from MILL_ORIGIN:
// dashboard and auto pass through; empty or any other value is cli.
func opsOrigin(env Env) string {
	switch o := env.getenv(store.OpOriginEnv); o {
	case store.OpOriginDashboard, store.OpOriginAuto:
		return o
	default:
		return store.OpOriginCLI
	}
}

// recordOps records action once for each distinct goal in goals, with task and detail. It
// records nothing when mill itself runs the command (origin auto). Every goal is tried; the
// error names the action and says the intervention was not recorded.
func recordOps(ctx context.Context, env Env, s *store.Store, action string, goals []string, task, detail string) error {
	origin := opsOrigin(env)
	if origin == store.OpOriginAuto {
		return nil
	}
	seen := map[string]bool{}
	var errs []error
	for _, g := range goals {
		if g == "" || seen[g] {
			continue
		}
		seen[g] = true
		if err := s.RecordOperatorAction(ctx, g, action, origin, task, detail); err != nil {
			errs = append(errs, err)
		}
	}
	if err := errors.Join(errs...); err != nil {
		return fmt.Errorf("the %s intervention was not recorded, the command still runs: %w; run `mill doctor` to check the store", action, err)
	}
	return nil
}

// recordTaskOps records action for the goal of task, reporting a failure on stderr under
// command. A task without a goal records nothing.
func recordTaskOps(ctx context.Context, env Env, s *store.Store, command, action, task, detail string) {
	goalID, _ := store.SplitTaskID(task)
	if goalID == "" {
		return
	}
	if err := recordOps(ctx, env, s, action, []string{goalID}, task, detail); err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: %v\n", command, err)
	}
}
