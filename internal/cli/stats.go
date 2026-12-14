package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

func runStats(ctx context.Context, env Env, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		w := env.Stderr
		code := ExitUsage
		if len(args) > 0 {
			w, code = env.Stdout, ExitOK
		}
		fmt.Fprintln(w, "Usage:")
		fmt.Fprintln(w, "  mill stats models [--json]  first-pass rate, attempts and cost by size, complexity and model")
		fmt.Fprintln(w, "  mill stats goals [--json]   implementer, verifier and keeper cost per goal")
		fmt.Fprintln(w, "  mill stats ops [--goal <id>] [--json]")
		fmt.Fprintln(w, "                              operator interventions per goal and kind, or one goal's list")
		return code
	}
	switch args[0] {
	case "models":
		return runStatsModels(ctx, env, args[1:])
	case "goals":
		return runStatsGoals(ctx, env, args[1:])
	case "ops":
		return runStatsOps(ctx, env, args[1:])
	}
	fmt.Fprintf(env.Stderr, "mill stats: unknown subcommand %q\n", args[0])
	return ExitUsage
}

func runStatsModels(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "stats models")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill stats models: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	stats, err := s.ModelStats(ctx)
	if err != nil {
		return fail(err)
	}
	if *asJSON {
		return encodeJSON(env, "mill stats models", statsModelsDoc{Schema: schemaStatsModels, Models: stats})
	}
	if len(stats) == 0 {
		fmt.Fprintln(env.Stdout, "no tasks with attempts yet")
		return ExitOK
	}
	printModelStats(env.Stdout, stats)
	return ExitOK
}

func printModelStats(w io.Writer, stats []store.ModelStat) {
	fmt.Fprintf(w, "%-5s %-10s %-20s %6s %8s %12s %9s\n", "SIZE", "COMPLEXITY", "MODEL", "TASKS", "1ST-PASS", "AVG ATTEMPTS", "AVG $")
	for _, m := range stats {
		fmt.Fprintf(w, "%-5s %-10s %-20s %6d %7.0f%% %12.2f %9.2f\n",
			m.Size, m.Complexity, m.Model, m.Tasks, m.FirstAttemptPass*100, m.AvgAttempts, m.AvgCostUSD)
	}
}

func runStatsGoals(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "stats goals")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill stats goals: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	rows, total, err := s.GoalStats(ctx)
	if err != nil {
		return fail(err)
	}
	opsRows, _, err := s.GoalOps(ctx)
	if err != nil {
		return fail(err)
	}
	goals, sum := joinGoalOps(rows, total, opsRows)
	if *asJSON {
		return encodeJSON(env, "mill stats goals", statsGoalsDoc{Schema: schemaStatsGoals, Goals: goals, Total: sum})
	}
	if len(goals) == 0 {
		fmt.Fprintln(env.Stdout, "no goals with attempts yet")
		return ExitOK
	}
	printGoalStats(env.Stdout, goals, sum)
	return ExitOK
}

// joinGoalOps adds each goal's interventions (by goal id) to its stats row, and to the total
// the sum of the rows' interventions. A kind is null in the total only when it is null in every
// row.
func joinGoalOps(rows []store.GoalStat, total store.GoalStat, ops []store.GoalOps) ([]statsGoalRow, statsGoalRow) {
	byGoal := map[string]store.GoalOps{}
	for _, o := range ops {
		byGoal[o.Goal] = o
	}
	sum := statsGoalRow{GoalStat: total, Recorded: true, OpsCounts: map[string]*int{}}
	for _, k := range store.OpKinds {
		sum.OpsCounts[k] = nil
	}
	out := make([]statsGoalRow, 0, len(rows))
	for _, g := range rows {
		r := statsGoalRow{GoalStat: g, Recorded: true}
		if o, ok := byGoal[g.Goal]; ok {
			r.Ops, r.OpsCounts, r.Recorded = o.Total, o.Counts, o.Recorded
		}
		if r.OpsCounts == nil {
			// A goal without an ops row (not expected): no kind is known.
			r.OpsCounts = map[string]*int{}
			for _, k := range store.OpKinds {
				r.OpsCounts[k] = nil
			}
			r.Recorded = false
		}
		for _, k := range store.OpKinds {
			if n := r.OpsCounts[k]; n != nil {
				if sum.OpsCounts[k] == nil {
					sum.OpsCounts[k] = new(int)
				}
				*sum.OpsCounts[k] += *n
			}
		}
		sum.Ops += r.Ops
		sum.Recorded = sum.Recorded && r.Recorded
		out = append(out, r)
	}
	return out, sum
}

func printGoalStats(w io.Writer, rows []statsGoalRow, total statsGoalRow) {
	fmt.Fprintf(w, "%-8s %10s %9s %10s %9s %11s %10s %9s %8s %8s %9s %6s\n",
		"GOAL", "IMPL TOK", "IMPL $", "VERIFY TOK", "VERIFY $", "KEEPER TOK", "KEEPER $", "KEEPER %", "RESTACKS", "COMBINED", "CI FIXES", "OPS")
	row := func(r statsGoalRow) {
		g := r.GoalStat
		ops := strconv.Itoa(r.Ops)
		if !r.Recorded {
			ops += "*"
		}
		fmt.Fprintf(w, "%-8s %10d %9.2f %10d %9.2f %11d %10.2f %8.0f%% %8d %8d %9d %6s\n",
			g.Goal, g.ImplementerTokens, g.ImplementerUSD, g.VerifierTokens, g.VerifierUSD,
			g.KeeperTokens, g.KeeperUSD, g.KeeperShare*100, g.Restacks, g.CombinedChecks, g.CIFixes, ops)
	}
	for _, g := range rows {
		row(g)
	}
	total.Goal = "total"
	row(total)
}

// opsHeaders are the short column headers of mill stats ops, one per store.OpKinds kind.
var opsHeaders = map[string]string{
	store.OpSync: "SYNC", store.OpRetry: "RETRY", store.OpEdit: "EDIT", store.OpPlanEdit: "PLAN",
	store.OpAddTask: "ADD", store.OpDrop: "DROP", store.OpRebase: "REBASE", store.OpHookRun: "HOOK",
	store.OpSendBack: "BACK", store.OpReject: "REJECT", store.OpRunStart: "RUN",
	store.OpWatchStart: "WATCH", store.OpKilled: "KILLED", store.OpGrant: "GRANT",
}

// opsNotRecordedNote explains the `-` counts and the interventions missing from a goal
// created before interventions were recorded.
const opsNotRecordedNote = "-: not recorded for goals from before interventions were recorded"

func runStatsOps(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "stats ops")
	goal := fs.String("goal", "", "list the interventions of this goal")
	asJSON := fs.Bool("json", false, "print one JSON document")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill stats ops: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if *goal != "" {
		entries, recorded, err := s.GoalOpsList(ctx, *goal)
		if errors.Is(err, store.ErrNotFound) {
			return fail(fmt.Errorf("no goal %s; see mill goal list for the goals", *goal))
		}
		if err != nil {
			return fail(err)
		}
		if *asJSON {
			doc := statsOpsGoalDoc{Schema: schemaStatsOps, Goal: *goal, Recorded: recorded, Interventions: []statsOpsEntry{}}
			for _, e := range entries {
				doc.Interventions = append(doc.Interventions, statsOpsEntry(e))
			}
			return encodeJSON(env, "mill stats ops", doc)
		}
		printGoalOpsList(env.Stdout, *goal, entries, recorded)
		return ExitOK
	}
	rows, total, err := s.GoalOps(ctx)
	if err != nil {
		return fail(err)
	}
	if rows == nil {
		rows = []store.GoalOps{}
	}
	if *asJSON {
		return encodeJSON(env, "mill stats ops", statsOpsDoc{Schema: schemaStatsOps, Goals: rows, Total: total})
	}
	if len(rows) == 0 {
		fmt.Fprintln(env.Stdout, "no goals yet")
		return ExitOK
	}
	printGoalOps(env.Stdout, rows, total)
	return ExitOK
}

func printGoalOps(w io.Writer, rows []store.GoalOps, total store.GoalOps) {
	var b strings.Builder
	fmt.Fprintf(&b, "%-8s", "GOAL")
	for _, k := range store.OpKinds {
		fmt.Fprintf(&b, " %*s", opsColWidth(k), opsHeaders[k])
	}
	fmt.Fprintf(&b, " %5s", "TOTAL")
	fmt.Fprintln(w, b.String())
	legacy := false
	row := func(o store.GoalOps) {
		b.Reset()
		fmt.Fprintf(&b, "%-8s", o.Goal)
		for _, k := range store.OpKinds {
			v := "-"
			if n := o.Counts[k]; n != nil {
				v = strconv.Itoa(*n)
			}
			fmt.Fprintf(&b, " %*s", opsColWidth(k), v)
		}
		fmt.Fprintf(&b, " %5d", o.Total)
		fmt.Fprintln(w, b.String())
	}
	for _, o := range rows {
		legacy = legacy || !o.Recorded
		row(o)
	}
	total.Goal = "total"
	row(total)
	if legacy {
		fmt.Fprintln(w)
		fmt.Fprintln(w, opsNotRecordedNote)
	}
}

// opsColWidth is the width of kind's column: its header, at least 3.
func opsColWidth(kind string) int {
	return max(len(opsHeaders[kind]), 3)
}

func printGoalOpsList(w io.Writer, goal string, entries []store.OpEntry, recorded bool) {
	if len(entries) == 0 {
		fmt.Fprintf(w, "no interventions on goal %s\n", goal)
	}
	for _, e := range entries {
		touched := e.Task
		if touched == "" {
			touched = goal
		}
		line := fmt.Sprintf("%s  %-11s  %-12s  %s", e.At.Local().Format(time.RFC3339), e.Action, e.Origin, touched)
		if e.Detail != "" {
			line += "  " + e.Detail
		}
		fmt.Fprintln(w, line)
	}
	if !recorded {
		fmt.Fprintln(w)
		fmt.Fprintln(w, opsNotRecordedNote)
	}
}
