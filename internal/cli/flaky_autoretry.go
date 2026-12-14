package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// retryLandedFlakyHolds retries each blocked task of the repository held for a flaky gate
// (claimwork.FlakyHeld) whose every flake has a landed fix goal (store.LandedFlakyFix), as
// `mill task retry` does (retryHeld): it is moved onto its base and gated again. A task with
// a fix still to land stays held; one another process holds is left for the next pass. Each
// retry is recorded as an operator action of origin auto and printed to out, with what to do
// next when it failed. who names the command in the claim and in printed failures. Only a
// failure to list the held tasks is returned; a failure of one task is printed and the others
// go on.
func retryLandedFlakyHolds(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, who string, out io.Writer) error {
	blocked, err := s.TaskSummaries(ctx, store.TaskBlocked)
	if err != nil {
		return fmt.Errorf("list the blocked tasks to retry those whose flaky fix landed: %w", err)
	}
	for _, sum := range blocked {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		goals, ok, err := landedFixesOf(ctx, s, sum.ID)
		if err != nil {
			fmt.Fprintf(out, "%s: checking whether its flaky fix landed failed: %v; it stays held, run `mill task show %s`\n", sum.ID, err, sum.ID)
			continue
		}
		if !ok {
			continue
		}
		if err := retryLandedFlakyHold(ctx, env, s, cfg, paths, who, out, sum.ID, goals); err != nil {
			fmt.Fprintf(out, "%s: its flaky fix %s landed; the retry failed: %v; run `mill task retry %s` to try again\n",
				sum.ID, strings.Join(goals, ", "), err, sum.ID)
		}
	}
	return nil
}

// landedFixesOf reports whether task id is held for a flaky gate and every flake it is held
// for has a landed fix, and returns those fix goals.
func landedFixesOf(ctx context.Context, s *store.Store, id string) (goals []string, ok bool, err error) {
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return nil, false, err
	}
	br, err := s.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if !claimwork.FlakyHeld(t, br) {
		return nil, false, nil
	}
	names, _, err := s.FlakyHeldFor(ctx, id)
	if err != nil || len(names) == 0 {
		return nil, false, err // a hold without a recorded flake waits for the operator
	}
	for _, n := range names {
		g, err := s.LandedFlakyFix(ctx, n)
		if err != nil {
			return nil, false, err
		}
		if g == "" {
			return nil, false, nil
		}
		if !slices.Contains(goals, g) {
			goals = append(goals, g)
		}
	}
	return goals, true, nil
}

// retryLandedFlakyHold claims task id and retries it (retryHeld) when it is still held, then
// records and prints the retry. A task another process holds is skipped without a word.
func retryLandedFlakyHold(ctx context.Context, env Env, s *store.Store, cfg config.Config, paths project.Paths, who string, out io.Writer, id string, goals []string) error {
	release, err := claimTasksAs(ctx, env, s, store.NewClaimer(who), id)
	var busy *store.BusyError
	if errors.As(err, &busy) {
		return nil
	}
	if err != nil {
		return err
	}
	defer release()
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return err
	}
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		return err
	}
	if !claimwork.FlakyHeld(t, br) {
		return nil // retried or changed by another process meanwhile
	}
	landed := strings.Join(goals, ", ")
	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		if err := s.RecordOperatorAction(ctx, goalID, store.OpRetry, store.OpOriginAuto, id, "flaky fix landed: "+landed); err != nil {
			fmt.Fprintf(env.Stderr, "mill %s: %v; the retry still runs, run `mill doctor` to check the store\n", who, err)
		}
	}
	renv := env
	renv.Stdout = out
	status, err := retryHeld(ctx, renv, s, cfg, paths, t)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "%s: its flaky fix %s landed; retried: %s\n", id, landed, status)
	return nil
}
