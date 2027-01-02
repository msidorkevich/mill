package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

const watchUsage = "Usage: mill watch [<goal>|<task>] [--once] [--interval <duration>]"

// maxActionWidth cuts the latest action so a line stays readable on a normal terminal.
const maxActionWidth = 80

func runWatch(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "watch")
	once := fs.Bool("once", false, "print once and exit")
	interval := fs.Duration("interval", 2*time.Second, "redraw interval")
	var sel string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sel, args = args[0], args[1:]
	}
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if *interval <= 0 {
		fmt.Fprintf(env.Stderr, "mill watch: --interval must be positive\n%s\n", watchUsage)
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill watch: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if sel != "" {
		if _, _, err := watchScope(ctx, s, sel); err != nil {
			return fail(err)
		}
	}

	if *once || !isTerminal(env.Stdout) {
		if err := renderWatch(ctx, env.Stdout, paths, cfg, s, sel, env.now()); err != nil {
			return fail(err)
		}
		return ExitOK
	}

	ctx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()
	tick := time.NewTicker(*interval)
	defer tick.Stop()
	for {
		fmt.Fprint(env.Stdout, "\x1b[H\x1b[2J")
		if err := renderWatch(ctx, env.Stdout, paths, cfg, s, sel, env.now()); err != nil && ctx.Err() == nil {
			return fail(err)
		}
		select {
		case <-ctx.Done():
			return ExitOK
		case <-tick.C:
		}
	}
}

// isTerminal reports whether w is a character device such as a terminal.
func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	st, err := f.Stat()
	return err == nil && st.Mode()&os.ModeCharDevice != 0
}

// watchScope resolves sel (a goal or task id; "" = everything) to a label for the counts line
// and the statuses of the tasks in scope.
func watchScope(ctx context.Context, s *store.Store, sel string) (label string, statuses map[string]string, err error) {
	statuses = map[string]string{}
	if sel == "" {
		sums, err := s.TaskSummaries(ctx, "")
		if err != nil {
			return "", nil, err
		}
		for _, t := range sums {
			statuses[t.ID] = t.Status
		}
		return "all tasks", statuses, nil
	}
	if !strings.Contains(sel, "/") {
		if _, gerr := s.GetGoal(ctx, sel); gerr == nil {
			tasks, err := s.GoalTasks(ctx, sel)
			if err != nil {
				return "", nil, err
			}
			for _, t := range tasks {
				statuses[t.ID] = t.Status
			}
			return "goal " + sel, statuses, nil
		} else if !errors.Is(gerr, store.ErrNotFound) {
			return "", nil, gerr
		}
	}
	t, err := s.GetTask(ctx, sel)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil, fmt.Errorf("no goal or task %q: list goals with `mill goal list`, tasks with `mill task list`", sel)
	}
	if err != nil {
		return "", nil, err
	}
	statuses[t.ID] = t.Status
	return "task " + sel, statuses, nil
}

func renderWatch(ctx context.Context, w io.Writer, paths project.Paths, cfg config.Config, s *store.Store, sel string,
	now time.Time) error {
	label, statuses, err := watchScope(ctx, s, sel)
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, st := range statuses {
		counts[st]++
	}
	var parts []string
	for _, st := range store.TaskStatuses {
		if counts[st] > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", counts[st], st))
		}
	}
	if len(parts) == 0 {
		parts = []string{"no tasks"}
	}
	fmt.Fprintf(w, "%s: %s\n\n", label, strings.Join(parts, ", "))

	all, err := s.RunningAttempts(ctx)
	if err != nil {
		return err
	}
	var running []store.Attempt
	for _, a := range all {
		if _, ok := statuses[a.TaskID]; ok {
			running = append(running, a)
		}
	}
	allStages, err := s.RunningStages(ctx)
	if err != nil {
		return err
	}
	queue, err := s.CommandQueue(ctx)
	if err != nil {
		return err
	}
	gates := waits.GateStates(queue)
	var stages []store.RunningStage
	for _, r := range allStages {
		if _, ok := statuses[r.TaskID]; !ok {
			continue
		}
		r.Phase = waits.GatePhase(r.Phase, gates[r.TaskID])
		// A gate waiting for the load shows the load it waits on, which its reason holds.
		if r.Phase == store.PhaseLoadWait {
			t, err := s.GetTask(ctx, r.TaskID)
			if err != nil {
				return err
			}
			if strings.HasPrefix(t.Reason, store.PhaseLoadWait+" (") {
				r.Phase = t.Reason
			}
		}
		stages = append(stages, r)
	}
	inTable := map[string]bool{}
	for _, a := range running {
		inTable[a.TaskID] = true
	}
	for _, r := range stages {
		inTable[r.TaskID] = true
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return err
	}
	moves := map[string]store.TaskClaim{} // the claims with a move phase
	for id, c := range claims {
		if c.MovePhase != "" {
			moves[id] = c
		}
	}
	rows, err := wrnRows(ctx, paths, cfg, s, sel, statuses, now)
	if err != nil {
		return err
	}
	// The table shows the claim of a task it lists through the task's move phase.
	rows = nowrun.Filter(rows, func(r nowrun.Row) bool { return r.Kind != nowrun.KindOperation || !inTable[r.TaskID] })
	var lines []string
	// A command of a task takes the place of its claim's row, and until the command's attempt
	// is recorded the table does not list the task either: the command's line shows the phase.
	shown := map[string]bool{}
	for _, r := range rows {
		c, moving := moves[r.TaskID]
		if moving && r.Kind == nowrun.KindOperation {
			r.State = moveDetail(c)
		}
		line := nowrun.Line(r, now)
		if moving && !inTable[r.TaskID] && !shown[r.TaskID] && (r.Kind == nowrun.KindCommand || r.Kind == nowrun.KindAgent) {
			line += "  now: " + moveDetail(c)
			shown[r.TaskID] = true
		}
		lines = append(lines, line)
	}
	if len(lines) == 0 && len(running) == 0 && len(stages) == 0 {
		fmt.Fprintln(w, "nothing running")
		return nil
	}
	for _, l := range lines {
		fmt.Fprintln(w, l)
	}
	if len(running) == 0 && len(stages) == 0 {
		return nil
	}
	if len(lines) > 0 {
		fmt.Fprintln(w)
	}
	return renderRunning(w, paths, running, stages, moves, now)
}

// wrnRows returns the running now rows at now of the tasks in statuses by group, and the repository commands
// when sel is empty (nothing narrows the watch).
func wrnRows(ctx context.Context, paths project.Paths, cfg config.Config, s *store.Store, sel string,
	statuses map[string]string, now time.Time) ([]nowrun.Row, error) {
	all, err := nowrun.Rows(ctx, s, runningOptions(s, paths.Root, cfg, func() time.Time { return now }))
	if err != nil {
		return nil, err
	}
	return nowrun.Filter(all, func(r nowrun.Row) bool {
		_, ok := statuses[r.TaskID]
		return ok || (r.TaskID == "" && sel == "")
	}), nil
}

// moveDetail describes the move phase of claim c; while it gates after a rebase, the newest
// gate log of the move follows, as for any gate.
func moveDetail(c store.TaskClaim) string {
	phase := c.MovePhase
	if r := []rune(phase); len(r) > maxActionWidth {
		phase = string(r[:maxActionWidth-1]) + "…"
	}
	if c.MovePhase == store.MovePhaseGating && c.MoveLogDir != "" {
		phase += ": " + gateLogDetail(c.MoveLogDir)
	}
	return phase
}

// withMovePhase puts the move phase of claim c before detail; without a move phase it
// returns detail as it is.
func withMovePhase(c store.TaskClaim, detail string) string {
	switch {
	case c.MovePhase == "":
		return detail
	case detail == "-":
		return moveDetail(c)
	}
	return moveDetail(c) + ": " + detail
}

func renderRunning(w io.Writer, paths project.Paths, running []store.Attempt, stages []store.RunningStage,
	moves map[string]store.TaskClaim, now time.Time) error {
	tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "TASK\tATTEMPT\tROLE\tELAPSED\tTOKENS\tCOST\tLATEST ACTION")
	for _, a := range running {
		cost := fmt.Sprintf("$%.2f", a.Usage.CostUSD)
		if a.CostEstimated {
			cost = "~" + cost
		}
		fmt.Fprintf(tw, "%s\t#%d\t%s\t%s\t%s\t%s\t%s\n", a.TaskID, a.N, a.Role,
			fmtElapsed(now.Sub(a.StartedAt)), fmtInt(a.Usage.Tokens(budget.CountBillable)), cost,
			withMovePhase(moves[a.TaskID], latestAction(a)))
	}
	for _, r := range stages {
		stage := r.Phase
		if stage == "" {
			stage = "running"
		}
		fmt.Fprintf(tw, "%s\t#%d\t%s\t%s\t-\t-\t%s\n", r.TaskID, r.N, stage,
			fmtElapsed(now.Sub(r.Since)), withMovePhase(moves[r.TaskID], stageDetail(paths, r)))
	}
	return tw.Flush()
}

// stageDetail describes a stage mill runs itself. For a gate it is the newest gate log's last
// non-empty line and its path; a task waiting for a gate slot (stage "waiting for gate") or
// for the load to drop (stage "waiting for load (<L> > gate_max_load <M>)") has no detail.
func stageDetail(paths project.Paths, r store.RunningStage) string {
	if r.Phase != store.PhaseGate {
		return "-"
	}
	return gateLogDetail(filepath.Join(paths.Runs, r.TaskID, fmt.Sprintf("a%d", r.N)))
}

// gateLogDetail is the last non-empty line of the newest gate log in dir and its path.
func gateLogDetail(dir string) string {
	logs, _ := filepath.Glob(filepath.Join(dir, "gate-*.log"))
	if len(logs) == 0 {
		return "(no gate log yet)"
	}
	newest, newestMod := "", time.Time{}
	sort.Strings(logs)
	for _, l := range logs {
		if st, err := os.Stat(l); err == nil && !st.ModTime().Before(newestMod) {
			newest, newestMod = l, st.ModTime()
		}
	}
	if newest == "" {
		return "(gate log unreadable: " + logs[0] + ")"
	}
	data, err := os.ReadFile(newest)
	if err != nil {
		return "(gate log unreadable: " + err.Error() + ")"
	}
	last := ""
	for _, line := range strings.Split(string(data), "\n") {
		if l := strings.TrimSpace(line); l != "" {
			last = l
		}
	}
	if r := []rune(last); len(r) > maxActionWidth {
		last = string(r[:maxActionWidth-1]) + "…"
	}
	if last == "" {
		return newest
	}
	return last + " (" + newest + ")"
}

func latestAction(a store.Attempt) string {
	if a.LogPath == "" {
		return "-"
	}
	act, err := runner.LastAction(a.LogPath)
	switch {
	case err != nil:
		return "(stream unreadable: " + err.Error() + ")"
	case act == "":
		return "-"
	}
	if r := []rune(act); len(r) > maxActionWidth {
		act = string(r[:maxActionWidth-1]) + "…"
	}
	return act
}

func fmtElapsed(d time.Duration) string {
	if d < 0 {
		d = 0
	}
	d = d.Round(time.Second)
	if h := int(d.Hours()); h > 0 {
		return fmt.Sprintf("%dh%02dm%02ds", h, int(d.Minutes())%60, int(d.Seconds())%60)
	}
	return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
}
