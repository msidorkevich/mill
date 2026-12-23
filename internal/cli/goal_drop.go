package cli

import (
	"context"
	"fmt"
	"strings"
)

const goalDropUsage = `mill goal drop <goal> -m "<why>"`

// runGoalDrop drops a goal: its pending and blocked tasks are dropped and the goal becomes
// dropped. The store refuses, and changes nothing, when any task has unlanded work.
func runGoalDrop(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "goal drop")
	why := fs.String("m", "", "why the goal is dropped (required)")
	id, code, ok := goalArg(env, "goal drop", goalDropUsage, fs, args)
	if !ok {
		return code
	}
	if strings.TrimSpace(*why) == "" {
		fmt.Fprintln(env.Stderr, "mill goal drop: -m is required: say why the goal is dropped")
		fmt.Fprintln(env.Stderr, "Usage: "+goalDropUsage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill goal drop: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()

	dropped, err := s.DropGoal(ctx, id, *why)
	if err != nil {
		return fail(err)
	}
	fmt.Fprintf(env.Stdout, "dropped goal %s: %s\n", id, *why)
	for _, t := range dropped {
		fmt.Fprintf(env.Stdout, "dropped %s\n", t)
	}
	if len(dropped) == 0 {
		fmt.Fprintln(env.Stdout, "no tasks to drop")
	}
	g, err := s.GetGoal(ctx, id)
	if err != nil {
		return fail(fmt.Errorf("goal %s is dropped, but reading its status failed: %w; check it with `mill goal show %s`", id, err, id))
	}
	fmt.Fprintf(env.Stdout, "goal %s is %s\n", id, g.Status)
	return ExitOK
}
