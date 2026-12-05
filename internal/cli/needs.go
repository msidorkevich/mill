package cli

import (
	"context"
	"fmt"
	"io"

	"github.com/msidorkevich/mill/internal/needs"
)

// runNeeds lists what waits for the operator. It reads the store only: no run lock, no claims.
func runNeeds(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "needs")
	goalID := fs.String("goal", "", "list only this goal's items")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill needs: %v\n", err)
		return ExitError
	}
	_, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if *goalID != "" {
		if _, err := s.GetGoal(ctx, *goalID); err != nil {
			return fail(fmt.Errorf("goal %s: %w; list the goals with `mill goal list`", *goalID, err))
		}
	}
	all, err := needs.Compute(ctx, s, cfg.BaseBranch)
	if err != nil {
		return fail(err)
	}
	items := []needs.Item{}
	for _, it := range all {
		if *goalID == "" || it.GoalID == *goalID {
			items = append(items, it)
		}
	}
	if *asJSON {
		return encodeJSON(env, "mill needs", needsDoc{Schema: schemaNeeds, Items: items})
	}
	printNeeds(env.Stdout, items)
	return ExitOK
}

// printNeeds prints one line per item: the goal, then "<task> — <what>" (the goal id stands in for
// the task of goal-level items), the reason when there is one, and the command that does it. The
// title is left out.
func printNeeds(w io.Writer, items []needs.Item) {
	if len(items) == 0 {
		fmt.Fprintln(w, "Nothing needs you.")
		return
	}
	for _, it := range items {
		task := it.TaskID
		if task == "" {
			task = it.GoalID
		}
		line := task + " — " + it.What
		if it.Reason != "" {
			line += " (reason: " + it.Reason + ")"
		}
		fmt.Fprintf(w, "%-6s %s  ->  %s\n", it.GoalID, line, it.Command)
	}
}
