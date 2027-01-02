package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/goalstatus"
	"github.com/msidorkevich/mill/internal/graph"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/planner"
	"github.com/msidorkevich/mill/internal/planview"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prurl"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waits"
)

func runPlan(ctx context.Context, env Env, args []string) int {
	if len(args) == 0 {
		planUsage(env.Stderr)
		return ExitUsage
	}
	switch args[0] {
	case "-h", "--help":
		planUsage(env.Stdout)
		return ExitOK
	case "show":
		return runPlanShow(ctx, env, args[1:])
	case "edit":
		return runPlanEdit(ctx, env, args[1:])
	case "approve":
		return runPlanApprove(ctx, env, args[1:])
	case "discard":
		return runPlanDiscard(ctx, env, args[1:])
	}
	return runPlanCreate(ctx, env, args)
}

func planUsage(w io.Writer) {
	fmt.Fprintln(w, "Usage:")
	fmt.Fprintln(w, "  mill plan \"<goal>\"                        let the planner agent write a plan; create a draft goal")
	fmt.Fprintln(w, "  mill plan --file plan.json                 create a draft goal from a written plan")
	fmt.Fprintln(w, "  mill plan show <goal> [--json] [--color]   show a goal's plan with its task tree")
	fmt.Fprintln(w, "  mill plan edit <goal> [--file plan.json]   replace a draft plan (opens $EDITOR without --file)")
	fmt.Fprintln(w, "  mill plan approve <goal>                   approve a draft plan and create its tasks")
	fmt.Fprintln(w, "  mill plan discard <goal>                   delete a draft goal that has no tasks")
}

// problems prints every problem in err, one per line.
func problems(w io.Writer, prefix string, err error) {
	var list []error
	if j, ok := err.(interface{ Unwrap() []error }); ok {
		list = j.Unwrap()
	} else {
		list = []error{err}
	}
	for _, e := range list {
		fmt.Fprintf(w, "%s  - %v\n", prefix, e)
	}
}

// loadPlan parses and validates plan JSON. A non-nil err means the plan is unusable.
func loadPlan(data []byte) (plan.Plan, error) {
	p, err := plan.Parse(data)
	if err != nil {
		return p, err
	}
	if err := p.Validate(plan.Options{}); err != nil {
		return p, err
	}
	return p, nil
}

func absPath(env Env, p string) string {
	if filepath.IsAbs(p) {
		return p
	}
	return filepath.Join(env.Dir, p)
}

// planToolchain is the plan warning rules of cfg (covering_checks, broad_checks, narrow_check
// and forge_workflow_push) for the repository at root, whose test files the warnings read.
func planToolchain(root string, cfg config.Config) plan.Toolchain {
	return plan.Toolchain{Covering: cfg.CoveringChecks, Broad: cfg.BroadChecks, NarrowCheck: cfg.NarrowCheck,
		WorkflowPush: cfg.ForgeWorkflowPush, Root: root}
}

func printWarnings(env Env, p plan.Plan, cfg config.Config, root string) {
	for _, w := range p.WarningsFor(cfg.CheckCmd, planToolchain(root, cfg)) {
		fmt.Fprintf(env.Stdout, "warning: %s\n", w)
	}
}

func runPlanCreate(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "plan")
	file := fs.String("file", "", "plan file (JSON)")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flagErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill plan: %v\n", err)
		return ExitError
	}
	if *file == "" {
		if fs.NArg() == 0 {
			planUsage(env.Stderr)
			return ExitUsage
		}
		return runPlanGoal(ctx, env, strings.Join(fs.Args(), " "))
	}
	if fs.NArg() > 0 {
		fmt.Fprintf(env.Stderr, "mill plan: unexpected arguments: %s (use either --file or a goal text)\n", strings.Join(fs.Args(), " "))
		return ExitUsage
	}
	data, err := os.ReadFile(absPath(env, *file))
	if err != nil {
		return fail(err)
	}
	p, err := loadPlan(data)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill plan: %s is not a valid plan:\n", *file)
		problems(env.Stderr, "", err)
		fmt.Fprintln(env.Stderr, "Fix the problems and run `mill plan --file` again. No goal was created.")
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	g, err := createDraftGoal(ctx, s, p)
	if err != nil {
		return fail(err)
	}
	printDraftGoal(env, g, p, cfg, paths.Root)
	return ExitOK
}

// createDraftGoal stores a valid plan as a new draft goal.
func createDraftGoal(ctx context.Context, s *store.Store, p plan.Plan) (store.Goal, error) {
	raw, err := json.Marshal(p)
	if err != nil {
		return store.Goal{}, err
	}
	return s.CreateGoal(ctx, p.Goal, raw)
}

func printDraftGoal(env Env, g store.Goal, p plan.Plan, cfg config.Config, root string) {
	fmt.Fprintf(env.Stdout, "Created goal %s (draft): %s\n", g.ID, p.Goal)
	fmt.Fprintf(env.Stdout, "%d tasks\n", len(p.Tasks))
	printWarnings(env, p, cfg, root)
	fmt.Fprintf(env.Stdout, "\nNext: review with `mill plan show %s`, then `mill plan approve %s`.\n", g.ID, g.ID)
}

// wrapPlanRunner, when set, wraps the runner that mill plan passes to the planner. Tests use
// it to record the planner's requests; nil uses the pipeline's runner unchanged.
var wrapPlanRunner func(runner.Runner) runner.Runner

// plannerModel is the planner's model and why: the opencode or codex model for the planner
// when the planner runs on opencode or codex, else roles.planner.
func plannerModel(cfg config.Config) (model, why string) {
	switch cfg.Runner.KindFor(string(runner.RolePlanner)) {
	case "opencode":
		return cfg.Runner.Opencode.Models[string(runner.RolePlanner)], "opencode model for planner"
	case "codex":
		return cfg.Runner.Codex.Models[string(runner.RolePlanner)], "codex model for planner"
	}
	return cfg.Roles.Planner, "roles.planner"
}

// runPlanGoal asks the planner agent for a plan of goal and creates a draft goal from it.
func runPlanGoal(ctx context.Context, env Env, goal string) int {
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill plan: %v\n", err)
		return ExitError
	}
	if strings.TrimSpace(goal) == "" {
		return fail(errors.New("the goal text is empty: describe what you want built"))
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	runID, err := s.StartPlanRun(context.WithoutCancel(ctx), store.NewClaimer("plan"), paths.Root, goal, env.now())
	if err != nil {
		return fail(fmt.Errorf("record the planning run: %w; nothing was planned, run `mill plan` again", err))
	}
	code, goalID := planGoal(ctx, env, paths, cfg, s, goal)
	if err := s.EndPlanRun(context.WithoutCancel(ctx), runID, env.now(), goalID); err != nil {
		fmt.Fprintf(env.Stderr, "mill plan: record the end of the planning run: %v; the dashboard may list this run as planning until another `mill plan` starts in this repository\n", err)
		if code == ExitOK {
			code = ExitError
		}
	}
	return code
}

// planGoal runs the planner for goal and creates the draft goal. It returns the exit code and
// the id of the created goal, "" when none was created.
func planGoal(ctx context.Context, env Env, paths project.Paths, cfg config.Config, s *store.Store, goal string) (int, string) {
	fail := func(err error) (int, string) {
		fmt.Fprintf(env.Stderr, "mill plan: %v\n", err)
		return ExitError, ""
	}
	p, agentEnv, err := newPipelineAllow(env, "plan", paths, cfg, "", s, env.Stdout)
	if err != nil {
		return fail(err)
	}
	// The opencode runner refuses a run directory inside the directory it runs in, and the
	// planner runs in the repository, so an opencode planner keeps its logs beside the
	// worktrees instead of in .mill/runs.
	runs := paths.Runs
	if cfg.Runner.KindFor(string(runner.RolePlanner)) == "opencode" {
		runs = filepath.Join(cfg.Worktrees(paths.Root, p.Home), ".runs")
	}
	logDir, err := newPlanLogDir(runs)
	if err != nil {
		return fail(err)
	}
	allow := append(append(append([]string{}, host.DefaultEnvAllow...), cfg.EnvAllow...), agentEnv[runner.RolePlanner]...)
	r := p.Runner
	if br, ok := r.(*runner.ByRole); ok {
		r = br.RunnerFor(runner.RolePlanner)
	}
	if wrapPlanRunner != nil {
		r = wrapPlanRunner(r)
	}

	model, modelWhy := plannerModel(cfg)
	fmt.Fprintf(env.Stdout, "Planning (model %s, %s, logs in %s)...\n", model, modelWhy, logDir)
	res, err := planner.Generate(ctx, planner.Options{
		Runner: r, Goal: goal, Root: paths.Root, CheckCmd: cfg.CheckCmd, NarrowCheck: cfg.NarrowCheck,
		PlanRules: planToolchain(paths.Root, cfg),
		Model:     model, Budget: cfg.AttemptBudget("M"), Count: cfg.Budget.Count,
		LogDir: logDir, ProtectedPaths: []string{paths.MillDir}, Env: host.AllowEnv(os.Environ(), allow),
		TmpDir:  filepath.Join(cfg.Worktrees(paths.Root, p.Home), ".tmp", "plan-"+filepath.Base(logDir)),
		Timeout: cfg.Runner.AttemptTimeout.Duration,
	})
	cost := fmt.Sprintf("planning cost: %s tokens (billable), $%.2f in %d agent call(s)",
		fmtInt(res.Usage.Tokens(budget.CountBillable)), res.Usage.CostUSD, res.Calls)
	var invalid *planner.InvalidPlanError
	if errors.As(err, &invalid) {
		path := filepath.Join(logDir, "plan.json")
		if werr := os.WriteFile(path, append([]byte(res.Raw), '\n'), 0o644); werr != nil {
			fmt.Fprintf(env.Stderr, "mill plan: could not save the last plan: %v\n", werr)
			path = ""
		}
		fmt.Fprintln(env.Stderr, "mill plan: the planner's plan is still invalid after one retry:")
		for _, pr := range invalid.Problems {
			fmt.Fprintf(env.Stderr, "  - %s\n", pr)
		}
		if path != "" {
			fmt.Fprintf(env.Stderr, "The last plan is saved in %s\nFix it and run `mill plan --file %s`.\n", path, path)
		}
		fmt.Fprintf(env.Stderr, "No goal was created (%s).\n", cost)
		return ExitError, ""
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill plan: %v\nNo goal was created (%s); logs are in %s.\n", err, cost, logDir)
		return ExitError, ""
	}
	g, err := createDraftGoal(ctx, s, res.Plan)
	if err != nil {
		return fail(err)
	}
	switch res.Revision {
	case planner.RevisionKept:
		fmt.Fprintln(env.Stdout, "The plan was revised once for broad task checks.")
	case planner.RevisionRejected:
		fmt.Fprintln(env.Stdout, "The planner's revision for broad task checks was rejected; kept the first plan:")
		for _, pr := range res.RevisionProblems {
			fmt.Fprintf(env.Stdout, "  - %s\n", pr)
		}
	}
	printDraftGoal(env, g, res.Plan, cfg, paths.Root)
	fmt.Fprintf(env.Stdout, "%s\n", strings.ToUpper(cost[:1])+cost[1:])
	return ExitOK, g.ID
}

// newPlanLogDir creates .mill/runs/plans/<timestamp>/, adding a suffix if it exists.
func newPlanLogDir(runs string) (string, error) {
	base := filepath.Join(runs, "plans", time.Now().UTC().Format("20060102-150405"))
	if err := os.MkdirAll(filepath.Dir(base), 0o755); err != nil {
		return "", err
	}
	dir := base
	for i := 2; ; i++ {
		err := os.Mkdir(dir, 0o755)
		if err == nil {
			return dir, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		dir = fmt.Sprintf("%s-%d", base, i)
	}
}

// goalArg parses "<goal> [flags]" with the id before or after the flags.
func goalArg(env Env, name, usage string, fs interface {
	Parse([]string) error
	NArg() int
	Arg(int) string
}, args []string) (string, int, bool) {
	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flagErrHelp) {
			return "", ExitOK, false
		}
		return "", ExitUsage, false
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	} else if fs.NArg() > 0 || id == "" {
		fmt.Fprintln(env.Stderr, "Usage: "+usage)
		return "", ExitUsage, false
	}
	return id, 0, true
}

type planTask struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Kind       string `json:"kind"`
	Size       string `json:"size"`
	Complexity string `json:"complexity"`
	// ComplexityReason is the planner's reason for the complexity.
	ComplexityReason string `json:"complexity_reason"`
	// Model is the model the task's first attempt runs on; "" when the config maps none.
	Model    string `json:"model"`
	ModelWhy string `json:"model_why"`
	// CostLowUSD and CostHighUSD estimate the task's cost; null when a model has no rates.
	CostLowUSD  *float64 `json:"cost_low_usd"`
	CostHighUSD *float64 `json:"cost_high_usd"`
	// CostBasis is "stats" when the estimate comes from the costs of CostTasks past tasks of
	// the same size, complexity and model, "budget" when it comes from budget limits.
	CostBasis string `json:"cost_basis"`
	CostTasks int    `json:"cost_tasks"`
	// costAvgUSD is the mean past-task cost behind a "stats" estimate.
	costAvgUSD float64
	DependsOn  []string `json:"depends_on"`
	Owns       []string `json:"owns"`
	Checks     []string `json:"checks"`
	Acceptance []string `json:"acceptance"`
	Status     string   `json:"status,omitempty"`
	Phase      string   `json:"phase,omitempty"`
}

func runPlanShow(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "plan show")
	asJSON := fs.Bool("json", false, "print one JSON document")
	color := fs.Bool("color", false, "force colour in the task tree (NO_COLOR disables it)")
	id, code, ok := goalArg(env, "plan show", "mill plan show <goal> [--json] [--color]", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill plan show: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	g, err := s.GetGoal(ctx, id)
	if err != nil {
		return fail(err)
	}
	var p plan.Plan
	if g.Status == store.GoalDraft {
		if p, err = plan.Parse(g.Plan); err != nil {
			return fail(fmt.Errorf("stored plan of %s is unreadable: %w", id, err))
		}
	} else {
		// Tasks and dependencies come from the rows, which include tasks added after approval.
		// The stored JSON only supplies what the rows lack (the assumptions); when it is
		// unreadable the rows are shown without them.
		if p, err = s.GoalGraph(ctx, id); err != nil {
			return fail(err)
		}
		if jp, perr := plan.Parse(g.Plan); perr == nil {
			p.Goal, p.Assumptions = jp.Goal, jp.Assumptions
		} else {
			g.Plan = nil // not valid JSON, so it cannot be embedded in the document
		}
	}
	var views []planview.Task
	if g.Status == store.GoalDraft {
		views, err = planview.Planned(ctx, cfg, s, g)
	} else {
		views, err = planview.FromPlan(ctx, cfg, s, g.ID, p)
	}
	if err != nil {
		return fail(err)
	}
	var tasks []planTask
	for _, v := range views {
		pt := planTask{ID: v.ID, Title: v.Title, Kind: v.Kind, Size: v.Size, DependsOn: nz(v.DependsOn),
			Owns: nz(v.Owns), Checks: nz(v.Checks), Acceptance: nz(v.Acceptance),
			Complexity: v.Complexity, ComplexityReason: v.ComplexityReason,
			Model: v.Model, ModelWhy: v.ModelWhy, CostLowUSD: v.CostLowUSD, CostHighUSD: v.CostHighUSD,
			CostBasis: v.CostBasis, CostTasks: v.CostTasks, costAvgUSD: v.CostAvgUSD}
		if g.Status != store.GoalDraft {
			st, err := s.GetTask(ctx, store.TaskID(g.ID, v.ID))
			if err != nil {
				return fail(err)
			}
			pt.Status, pt.Phase = st.Status, st.Phase
		}
		tasks = append(tasks, pt)
	}
	chain, err := longestChain(ctx, s, tasks)
	if err != nil {
		return fail(err)
	}
	warnings := p.WarningsFor(cfg.CheckCmd, planToolchain(paths.Root, cfg))
	if warnings == nil {
		warnings = []string{}
	}

	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(planDoc{schemaPlan, g, tasks, chain, warnings}); err != nil {
			return fail(err)
		}
		return ExitOK
	}
	w := env.Stdout
	fmt.Fprintf(w, "%s: %s\n", g.ID, g.Title)
	fmt.Fprintf(w, "  status    %s\n", g.Status)
	if g.Reason != "" {
		fmt.Fprintf(w, "  reason    %s\n", g.Reason)
	}
	if len(p.Assumptions) > 0 {
		fmt.Fprintln(w, "\nAssumptions:")
		for _, a := range p.Assumptions {
			fmt.Fprintf(w, "  - %s\n", a)
		}
	}
	var tg graph.Graph
	for _, t := range tasks {
		status := t.Status
		if status == "" {
			status = store.TaskPending
		}
		tg.Nodes = append(tg.Nodes, graph.Node{ID: t.ID, Label: t.ID, Status: status, Phase: t.Phase})
		for _, d := range t.DependsOn {
			tg.Edges = append(tg.Edges, graph.Edge{From: t.ID, To: d})
		}
	}
	rows, err := graph.Tree(tg)
	if err != nil {
		return fail(fmt.Errorf("cannot draw the task tree of %s: %w; fix the plan with `mill plan edit %s`", id, err, id))
	}
	var tree strings.Builder
	noColor := env.getenv("NO_COLOR")
	if err := graph.RenderTree(&tree, rows, graph.UseColor(env.Stdout, noColor, *color)); err != nil {
		return fail(err)
	}
	fmt.Fprintln(w, "\nGraph:")
	for _, line := range strings.Split(strings.TrimSuffix(tree.String(), "\n"), "\n") {
		fmt.Fprintf(w, "  %s\n", line)
	}
	fmt.Fprintf(w, "\nTasks (%d, in dependency order):\n", len(tasks))
	checksLabel := "checks"
	if g.Status == store.GoalDraft {
		checksLabel = "checks (untrusted until approved)"
	}
	for i, t := range tasks {
		fmt.Fprintf(w, "\n%d. %s: %s\n", i+1, t.ID, t.Title)
		fmt.Fprintf(w, "   kind        %s, size %s\n", t.Kind, t.Size)
		reason := t.ComplexityReason
		if reason == "" {
			reason = "no reason given"
		}
		fmt.Fprintf(w, "   complexity  %s (%s)\n", t.Complexity, reason)
		model := t.Model
		if model == "" {
			model = "(none)"
		}
		est := costRange(t.CostLowUSD, t.CostHighUSD)
		switch {
		case t.CostBasis == "stats":
			est += fmt.Sprintf(" (avg $%.2f, from %d past tasks)", t.costAvgUSD, t.CostTasks)
		case t.CostLowUSD != nil:
			est += " (from budget limits)"
		}
		fmt.Fprintf(w, "   model       %s (%s), est. %s\n", model, t.ModelWhy, est)
		if t.Status != "" {
			st := t.Status
			if t.Phase != "" {
				st += " (" + t.Phase + ")"
			}
			fmt.Fprintf(w, "   status      %s\n", st)
		}
		fmt.Fprintf(w, "   depends_on  %s\n", listOrNone(t.DependsOn))
		fmt.Fprintf(w, "   owns        %s\n", listOrNone(t.Owns))
		fmt.Fprintf(w, "   %s\n", checksLabel)
		for _, c := range t.Checks {
			fmt.Fprintf(w, "     $ %s\n", c)
		}
		if len(t.Checks) == 0 {
			fmt.Fprintln(w, "     (none)")
		}
		fmt.Fprintln(w, "   acceptance")
		for _, a := range t.Acceptance {
			fmt.Fprintf(w, "     - %s\n", a)
		}
	}
	var lo, hi float64
	unpriced, fromStats, fromBudget := 0, 0, 0
	for _, t := range tasks {
		if t.CostLowUSD == nil {
			unpriced++
			continue
		}
		if t.CostBasis == "stats" {
			fromStats++
		} else {
			fromBudget++
		}
		lo, hi = lo+*t.CostLowUSD, hi+*t.CostHighUSD
	}
	basis := fmt.Sprintf("(%d from past tasks, %d from budget limits)", fromStats, fromBudget)
	switch {
	case unpriced == len(tasks):
		fmt.Fprintln(w, "\nEstimated cost: unknown (no task's model has prices; add [prices] to the config)")
	case unpriced > 0:
		fmt.Fprintf(w, "\nEstimated cost: $%.2f–$%.2f %s, excluding %d task(s) with unknown cost\n", lo, hi, basis, unpriced)
	default:
		fmt.Fprintf(w, "\nEstimated cost: $%.2f–$%.2f %s\n", lo, hi, basis)
	}
	if len(chain.IDs) > 0 {
		dur := "unknown (needs past attempts of each task's size, complexity and model, and past gates)"
		if chain.EstimateMS != nil {
			dur = (time.Duration(*chain.EstimateMS) * time.Millisecond).Round(time.Second).String()
		}
		noun := "tasks"
		if len(chain.IDs) == 1 {
			noun = "task"
		}
		fmt.Fprintf(w, "Longest chain: %s (%d %s), est. duration %s\n", strings.Join(chain.IDs, " → "), len(chain.IDs), noun, dur)
	}
	if len(warnings) > 0 {
		fmt.Fprintln(w, "\nWarnings:")
		for _, x := range warnings {
			fmt.Fprintf(w, "  - %s\n", x)
		}
	}
	if g.Status == store.GoalDraft {
		fmt.Fprintf(w, "\nNext: `mill plan edit %s` to change it, or `mill plan approve %s`.\n", g.ID, g.ID)
	}
	return ExitOK
}

// planChain is the plan's longest dependency chain: its task ids in order and its estimated
// duration, nil when unknown.
type planChain struct {
	IDs        []string `json:"ids"`
	EstimateMS *int64   `json:"estimate_ms"`
}

// longestChain picks the longest dependency chain of tasks. A task's estimate is the median
// duration of past implementer attempts of its size, complexity and model plus the median
// gate duration. When every task has an estimate the chain with the longest estimated
// duration wins; otherwise the chain with the most tasks, with an unknown duration.
func longestChain(ctx context.Context, s *store.Store, tasks []planTask) (planChain, error) {
	gates, err := s.GateDurations(ctx)
	if err != nil {
		return planChain{}, err
	}
	var gr graph.Graph
	est := map[string]int64{}
	known := len(gates) > 0
	for _, t := range tasks {
		gr.Nodes = append(gr.Nodes, graph.Node{ID: t.ID, Label: t.ID})
		for _, d := range t.DependsOn {
			gr.Edges = append(gr.Edges, graph.Edge{From: t.ID, To: d})
		}
		if !known || t.Model == "" {
			known = false
			continue
		}
		past, err := s.AttemptDurations(ctx, t.Size, t.Complexity, t.Model)
		if err != nil {
			return planChain{}, err
		}
		if len(past) == 0 {
			known = false
			continue
		}
		est[t.ID] = median(past) + median(gates)
	}
	weight := func(string) int64 { return 1 }
	if known {
		weight = func(id string) int64 { return est[id] }
	}
	ids, total, err := graph.LongestChain(gr, weight)
	if err != nil {
		return planChain{}, fmt.Errorf("find the longest dependency chain: %w", err)
	}
	c := planChain{IDs: nz(ids)}
	if known && len(ids) > 0 {
		c.EstimateMS = &total
	}
	return c, nil
}

// median returns the median of the ascending values (the mean of the middle two for an
// even count).
func median(sorted []int64) int64 {
	n := len(sorted)
	if n%2 == 1 {
		return sorted[n/2]
	}
	return (sorted[n/2-1] + sorted[n/2]) / 2
}

func costRange(lo, hi *float64) string {
	if lo == nil || hi == nil {
		return "unknown"
	}
	return fmt.Sprintf("$%.2f–$%.2f", *lo, *hi)
}

func nz(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

func listOrNone(s []string) string {
	if len(s) == 0 {
		return "(none)"
	}
	return strings.Join(s, ", ")
}

func runPlanEdit(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "plan edit")
	file := fs.String("file", "", "plan file (JSON) that replaces the plan")
	id, code, ok := goalArg(env, "plan edit", "mill plan edit <goal> [--file plan.json]", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill plan edit: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	g, err := s.GetGoal(ctx, id)
	if err != nil {
		return fail(err)
	}
	if g.Status != store.GoalDraft {
		return fail(fmt.Errorf("goal %s is %s: the plan is approved and can no longer be edited", id, g.Status))
	}

	path := *file
	temp := false
	if path == "" {
		cur, err := plan.Parse(g.Plan)
		if err != nil {
			return fail(fmt.Errorf("stored plan of %s is unreadable: %w", id, err))
		}
		data, err := json.MarshalIndent(cur, "", "  ")
		if err != nil {
			return fail(err)
		}
		path, err = editTemp(ctx, env, "mill-plan-"+id, data)
		if err != nil {
			return fail(fmt.Errorf("%w; the plan was not changed", err))
		}
		temp = true
	} else {
		path = absPath(env, path)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return fail(err)
	}
	p, err := loadPlan(data)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill plan edit: the plan in %s is not valid; %s is unchanged:\n", path, id)
		problems(env.Stderr, "", err)
		if temp {
			fmt.Fprintf(env.Stderr, "Your edit is kept in %s\nFix it, then run `mill plan edit %s --file %s`.\n", path, id, path)
		}
		return ExitError
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return fail(err)
	}
	if err := s.UpdateGoalPlan(ctx, id, raw); err != nil {
		return fail(err)
	}
	if temp {
		os.Remove(path)
	}
	fmt.Fprintf(env.Stdout, "Updated plan of %s (%d tasks)\n", id, len(p.Tasks))
	printWarnings(env, p, cfg, paths.Root)
	fmt.Fprintf(env.Stdout, "\nNext: `mill plan show %s`, then `mill plan approve %s`.\n", id, id)
	return ExitOK
}

func runPlanApprove(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "plan approve")
	id, code, ok := goalArg(env, "plan approve", "mill plan approve <goal>", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill plan approve: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	g, err := s.GetGoal(ctx, id)
	if err != nil {
		return fail(err)
	}
	if g.Status != store.GoalDraft {
		return fail(fmt.Errorf("goal %s is %s, not draft: only a draft plan can be approved", id, g.Status))
	}
	p, err := loadPlan(g.Plan)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill plan approve: the stored plan of %s is not valid:\n", id)
		problems(env.Stderr, "", err)
		fmt.Fprintf(env.Stderr, "Fix it with `mill plan edit %s`.\n", id)
		return ExitError
	}
	if err := s.ApproveGoal(ctx, id, p); err != nil {
		return fail(err)
	}
	fmt.Fprintf(env.Stdout, "Approved %s: %d tasks created\n", id, len(p.Tasks))
	printWarnings(env, p, cfg, paths.Root)
	return startRunAfterApprove(env, paths, id)
}

// startRunAfterApprove starts `mill run` (every goal) detached when no run holds the run lock,
// so the approved goal id is picked up; a running scheduler picks it up from the store itself.
func startRunAfterApprove(env Env, paths project.Paths, id string) int {
	fail := func(what string, err error) int {
		fmt.Fprintf(env.Stderr, "mill plan approve: %s: %v; %s is approved, run `mill run` to run it\n", what, err, id)
		return ExitError
	}
	_, _, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return fail("cannot tell whether mill run holds the run lock", err)
	}
	start := env.starter()
	if held || start == nil {
		fmt.Fprintf(env.Stdout, "\nNext: `mill run %s`.\n", id)
		return ExitOK
	}
	logPath := filepath.Join(paths.Runs, "run-approve-"+env.now().UTC().Format("20060102-150405")+".log")
	exe, err := os.Executable()
	var pid int
	if err == nil {
		pid, err = start(exe, paths.Root, []string{"run"}, logPath, store.OpOriginCLI)
	}
	if err != nil {
		return fail("starting `mill run` in the background failed", err)
	}
	fmt.Fprintf(env.Stdout, "\nStarted mill run in the background (pid %d); log: %s. Follow it with mill watch or mill tui.\n", pid, logPath)
	return ExitOK
}

func runPlanDiscard(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "plan discard")
	id, code, ok := goalArg(env, "plan discard", "mill plan discard <goal>", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill plan discard: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if err := s.DeleteDraftGoal(ctx, id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fail(fmt.Errorf("%w; list goals with `mill goal list`", err))
		}
		var other *store.OtherRepoError
		if errors.As(err, &other) {
			// The error names the repository and says to run the command there; the draft-only
			// hint below would point at `mill goal show`, which fails here too.
			return fail(err)
		}
		fmt.Fprintf(env.Stderr, "mill plan discard: %v\n", err)
		fmt.Fprintf(env.Stderr, "Only a draft goal with no tasks can be discarded; leave this goal as it is, and see its tasks with `mill goal show %s`.\n", id)
		return ExitError
	}
	fmt.Fprintf(env.Stdout, "discarded draft goal %s\n", id)
	return ExitOK
}

func runGoal(ctx context.Context, env Env, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		w := env.Stderr
		code := ExitUsage
		if len(args) > 0 {
			w, code = env.Stdout, ExitOK
		}
		fmt.Fprintln(w, "Usage:")
		fmt.Fprintln(w, "  mill goal list [--all] [--json]     list open goals, oldest first (--all: landed and dropped goals too)")
		fmt.Fprintln(w, "  mill goal show <goal> [--json]      show a goal, its tasks and spend")
		fmt.Fprintln(w, "  mill goal graph <goal> [--mermaid]  draw the goal's task graph (or print it as Mermaid)")
		fmt.Fprintln(w, "  mill goal add-task <goal> --file <task.json>  add a task to an approved goal")
		fmt.Fprintln(w, "  mill goal drop <goal> -m \"<why>\"   drop a goal and its pending and blocked tasks")
		return code
	}
	switch args[0] {
	case "list":
		return runGoalList(ctx, env, args[1:])
	case "show":
		return runGoalShow(ctx, env, args[1:])
	case "graph":
		return runGoalGraph(ctx, env, args[1:])
	case "add-task":
		return runGoalAddTask(ctx, env, args[1:])
	case "drop":
		return runGoalDrop(ctx, env, args[1:])
	}
	fmt.Fprintf(env.Stderr, "mill goal: unknown subcommand %q\n", args[0])
	return ExitUsage
}

type goalSummary struct {
	ID            string       `json:"id"`
	Title         string       `json:"title"`
	Status        string       `json:"status"`
	TasksTotal    int          `json:"tasks_total"`
	TasksVerified int          `json:"tasks_verified"`
	TasksDropped  int          `json:"tasks_dropped"`
	Usage         budget.Usage `json:"usage"`
}

func runGoalList(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "goal list")
	asJSON := fs.Bool("json", false, "print one JSON document")
	all := fs.Bool("all", false, "include landed and dropped goals")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill goal list: %v\n", err)
		return ExitError
	}
	paths, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return fail(err)
	}
	sh, err := loadShownState(ctx, s, paths)
	if err != nil {
		return fail(err)
	}
	rows := []goalSummary{}
	for _, g := range goals {
		if !*all && store.GoalClosed(g.Status) {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return fail(err)
		}
		u, err := s.GoalUsage(ctx, g.ID)
		if err != nil {
			return fail(err)
		}
		status, _ := sh.shown(g, tasks)
		r := goalSummary{ID: g.ID, Title: g.Title, Status: status, TasksTotal: len(tasks), Usage: u}
		for _, t := range tasks {
			switch {
			case store.Done(t.Status):
				r.TasksVerified++
			case t.Status == store.TaskDropped:
				// A dropped task never runs again, so it counts as finished.
				r.TasksVerified++
				r.TasksDropped++
			}
		}
		rows = append(rows, r)
	}
	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(goalListDoc{schemaGoalList, rows}); err != nil {
			return fail(err)
		}
		return ExitOK
	}
	if len(rows) == 0 {
		fmt.Fprintln(env.Stdout, "no goals")
		return ExitOK
	}
	tw := tabwriter.NewWriter(env.Stdout, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tTASKS\tTOKENS\tCOST\tTITLE")
	for _, r := range rows {
		fmt.Fprintf(tw, "%s\t%s\t%d/%d\t%s\t%.2f\t%s\n", r.ID, r.Status, r.TasksVerified, r.TasksTotal,
			fmtInt(r.Usage.Tokens(budget.CountBillable)), r.Usage.CostUSD, r.Title)
	}
	tw.Flush()
	return ExitOK
}

type goalTask struct {
	store.TaskSummary
	LocalID   string   `json:"local_id"`
	DependsOn []string `json:"depends_on"`
	// PR is the task's PR number, "" when none; only `mill goal graph` reads it.
	PR string `json:"-"`
}

func runGoalShow(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "goal show")
	asJSON := fs.Bool("json", false, "print one JSON document")
	id, code, ok := goalArg(env, "goal show", "mill goal show <goal> [--json]", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill goal show: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	v, err := loadGoalView(ctx, s, id)
	if err != nil {
		return fail(err)
	}
	sh, err := loadShownState(ctx, s, paths)
	if err != nil {
		return fail(err)
	}
	goalTasks, err := s.GoalTasks(ctx, id)
	if err != nil {
		return fail(err)
	}
	v.Goal.Status, v.Goal.Reason = sh.shown(v.Goal, goalTasks)

	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(goalDoc{schemaGoal, v.Goal, v.Usage, v.Tasks, v.FollowUps}); err != nil {
			return fail(err)
		}
		return ExitOK
	}
	if v.Goal.Status == store.GoalDraft && len(v.Tasks) == 0 {
		if v.Planned, err = planview.Planned(ctx, cfg, s, v.Goal); err != nil {
			return fail(err)
		}
	}
	var waiting []string
	for _, t := range goalTasks {
		if t.Status == store.TaskPending || t.Status == store.TaskVerified && t.Approved {
			waiting = append(waiting, t.ID)
		}
	}
	if v.Waiting, err = cstWaitTexts(ctx, s, waiting, waitOptions(s, paths.Root, cfg, env.now)); err != nil {
		return fail(err)
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return fail(fmt.Errorf("read what mill does with the tasks of %s: %w", id, err))
	}
	v.Moving = map[string]string{}
	for taskID, c := range claims {
		v.Moving[taskID] = c.MovePhase
	}
	v.StatusLabels = map[string]string{}
	for _, t := range v.Tasks {
		if t.Status != store.TaskCIGreen {
			continue
		}
		wait, err := needs.MergeOrderWait(ctx, s, t.ID)
		if err != nil {
			return fail(fmt.Errorf("read the merge order of %s: %w", t.ID, err))
		}
		v.StatusLabels[t.ID] = needs.CIGreenLabel(wait)
	}
	opts, err := needsOptions(ctx, env, s, paths, cfg)
	if err != nil {
		return fail(err)
	}
	items, err := needs.Compute(ctx, s, opts)
	if err != nil {
		return fail(fmt.Errorf("read what the PRs of %s wait on: %w", id, err))
	}
	for _, it := range items {
		if it.Kind == needs.KindRunStopped && it.GoalID == id {
			v.RunStopped = it.What
		}
		if it.Kind != needs.KindMerge || !it.Info || it.GoalID != id || !strings.HasPrefix(it.What, "waiting:") {
			continue
		}
		subject := it.TaskID
		if it.PRNumber > 0 {
			subject = fmt.Sprintf("#%d", it.PRNumber)
		}
		v.ForgeWaits = append(v.ForgeWaits, subject+" "+it.What)
	}
	if len(v.ForgeWaits) > 0 {
		if v.KeeperActions, err = s.RecentKeeperActions(ctx, id, goalShowKeeperActions); err != nil {
			return fail(err)
		}
	}
	printGoalView(env.Stdout, v)
	return ExitOK
}

// shownState is what the shown status of a goal derives from besides its tasks: the live
// task claims and the scope of the live `mill run` of the repository, if any.
type shownState struct {
	claims map[string]store.TaskClaim
	held   bool
	scope  runlock.Scope
}

// loadShownState reads the live claims and probes the run lock. A lock that cannot be read
// fails: the shown status cannot be decided without it.
func loadShownState(ctx context.Context, s *store.Store, paths project.Paths) (shownState, error) {
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return shownState{}, fmt.Errorf("read the live task claims: %w; retry", err)
	}
	_, sc, held, err := runlock.Holder(paths.RunLock)
	if err != nil {
		return shownState{}, fmt.Errorf("read the run lock: %w; retry, or check who holds %s", err, paths.RunLock)
	}
	return shownState{claims: claims, held: held, scope: sc}, nil
}

// shown returns the status and reason to print for g with its tasks.
func (st shownState) shown(g store.Goal, tasks []store.Task) (string, string) {
	served := false
	if st.held && st.scope.Task == "" {
		goals := st.scope.Goals()
		served = len(goals) == 0 || slices.Contains(goals, g.ID)
	}
	return goalstatus.Shown(g, tasks, st.claims, served)
}

// goalShowKeeperActions is how many recent keeper actions `mill goal show` lists.
const goalShowKeeperActions = 5

// goalView is a goal with its spend and tasks, as `mill goal show` prints it.
type goalView struct {
	Goal  store.Goal
	Usage budget.Usage
	Tasks []goalTask
	// Waiting is the text of what each pending and each verified, approved task waits on, by
	// full task id; only `mill goal show` (text) reads it.
	Waiting map[string]string
	// Moving is the move phase of each task a live process has claimed ("" when it moves
	// none), by full task id; only `mill goal show` (text) reads it.
	Moving map[string]string
	// StatusLabels is the status text of each ci-green task that waits in merge order (see
	// needs.CIGreenLabel), by full task id; only `mill goal show` (text) reads it.
	StatusLabels map[string]string
	// ForgeWaits is one line per open published PR that waits on the forge ("#12 waiting: ...")
	// and KeeperActions the last keeper actions, newest first; only `mill goal show` (text)
	// reads them.
	ForgeWaits []string
	// RunStopped is the what of the run-stopped item of the goal ("the run of g1 (pid N)
	// stopped at ..."), "" when its run did not die; only `mill goal show` (text) reads it.
	RunStopped    string
	KeeperActions []store.KeeperAction
	// Planned is the planned tasks of a draft goal that has no task rows; only
	// `mill goal show` (text) reads it.
	Planned []planview.Task
	// FollowUps are the non-blocking verifier findings recorded for the goal's tasks, never
	// nil.
	FollowUps []store.FollowUp
}

func loadGoalView(ctx context.Context, s *store.Store, id string) (goalView, error) {
	var v goalView
	var err error
	if v.Goal, err = s.GetGoal(ctx, id); err != nil {
		return v, err
	}
	tasks, err := s.GoalTasks(ctx, id)
	if err != nil {
		return v, err
	}
	sums, err := s.TaskSummaries(ctx, "")
	if err != nil {
		return v, err
	}
	sumByID := map[string]store.TaskSummary{}
	for _, x := range sums {
		sumByID[x.ID] = x
	}
	if v.Usage, err = s.GoalUsage(ctx, id); err != nil {
		return v, err
	}
	v.Tasks = []goalTask{}
	for _, t := range tasks {
		deps, err := s.TaskDeps(ctx, t.ID)
		if err != nil {
			return v, err
		}
		local := []string{}
		for _, d := range deps {
			_, l := store.SplitTaskID(d)
			local = append(local, l)
		}
		_, l := store.SplitTaskID(t.ID)
		v.Tasks = append(v.Tasks, goalTask{TaskSummary: sumByID[t.ID], LocalID: l, DependsOn: local, PR: prurl.Number(t.PRURL)})
	}
	if v.FollowUps, err = s.GoalFollowUps(ctx, id); err != nil {
		return v, err
	}
	return v, nil
}

// cstWaitTexts returns the text of what each of the tasks ids waits on, as internal/waits
// derives it, by task id. A task that waits on nothing is not in the map.
func cstWaitTexts(ctx context.Context, s *store.Store, ids []string, o waits.Options) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		w, ok, err := waits.Of(ctx, s, id, o)
		if err != nil {
			return nil, fmt.Errorf("read what %s waits on: %w", id, err)
		}
		if ok {
			out[id] = w.Text()
		}
	}
	return out, nil
}

// printPlannedTasks prints the tasks a draft goal's plan would create, with their estimated
// costs and the total, as `mill plan show` estimates them.
func printPlannedTasks(w io.Writer, goalID string, tasks []planview.Task) {
	fmt.Fprintf(w, "\nPlanned tasks (not created until `mill plan approve %s`):\n", goalID)
	tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSIZE\tMODEL\tDEPENDS ON\tEST. COST\tTITLE")
	var lo, hi float64
	unpriced := 0
	for _, t := range tasks {
		model := t.Model
		if model == "" {
			model = "(none)"
		}
		deps := depsColumn(t.DependsOn)
		if deps == "" {
			deps = "-"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", t.ID, t.Size, model, deps,
			costRange(t.CostLowUSD, t.CostHighUSD), t.Title)
		if t.CostLowUSD == nil || t.CostHighUSD == nil {
			unpriced++
			continue
		}
		lo, hi = lo+*t.CostLowUSD, hi+*t.CostHighUSD
	}
	tw.Flush()
	switch {
	case unpriced == len(tasks):
		fmt.Fprintln(w, "\nEstimated cost: unknown (no task's model has prices; add [prices] to the config)")
	case unpriced > 0:
		fmt.Fprintf(w, "\nEstimated cost: $%.2f–$%.2f, excluding %d task(s) with unknown cost\n", lo, hi, unpriced)
	default:
		fmt.Fprintf(w, "\nEstimated cost: $%.2f–$%.2f\n", lo, hi)
	}
}

// printGoalView prints a goal's status, spend and task table (`mill goal show`).
func printGoalView(w io.Writer, v goalView) {
	fmt.Fprintf(w, "%s: %s\n", v.Goal.ID, v.Goal.Title)
	fmt.Fprintf(w, "  status    %s\n", v.Goal.Status)
	if v.Goal.Reason != "" {
		fmt.Fprintf(w, "  reason    %s\n", v.Goal.Reason)
	}
	fmt.Fprintf(w, "  spend     %s tokens (billable), $%.2f\n", fmtInt(v.Usage.Tokens(budget.CountBillable)), v.Usage.CostUSD)
	if v.RunStopped != "" {
		fmt.Fprintf(w, "  run       %s; start it again with `mill run %s`\n", v.RunStopped, v.Goal.ID)
	}
	if len(v.Tasks) == 0 && len(v.Planned) > 0 {
		printPlannedTasks(w, v.Goal.ID, v.Planned)
		return
	}
	if len(v.Tasks) == 0 {
		fmt.Fprintf(w, "\nno tasks yet (the plan is %s)\n", v.Goal.Status)
		return
	}
	fmt.Fprintln(w)
	tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tDEPENDS ON\tATTEMPTS\tTOKENS\tCOST")
	for _, r := range v.Tasks {
		st := r.Status
		if label, ok := v.StatusLabels[r.ID]; ok {
			st = label
		}
		phase := r.Phase
		if move := v.Moving[r.ID]; move != "" {
			phase = move
		}
		if phase != "" {
			st += " (" + phase + ")"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%d\t%s\t%.2f\n", r.LocalID, st, depsColumn(r.DependsOn),
			r.Attempts, fmtInt(r.Usage.Tokens(budget.CountBillable)), r.Usage.CostUSD)
	}
	tw.Flush()
	first := true
	for _, r := range v.Tasks {
		reason := v.Waiting[r.ID]
		if reason == "" {
			continue
		}
		if first {
			fmt.Fprintln(w)
			first = false
		}
		fmt.Fprintf(w, "%s: %s\n", r.LocalID, reason)
	}
	printFollowUps(w, v.FollowUps)
	if len(v.ForgeWaits) == 0 {
		return
	}
	fmt.Fprintln(w, "\nWaiting on the forge")
	for _, l := range v.ForgeWaits {
		fmt.Fprintf(w, "  %s\n", l)
	}
	if len(v.KeeperActions) > 0 {
		fmt.Fprintln(w, "\nRecent keeper actions (newest first)")
		for _, a := range v.KeeperActions {
			_, local := store.SplitTaskID(a.TaskID)
			line := a.At.UTC().Format("2006-01-02 15:04:05Z") + "  " + a.Kind
			if local != "" {
				line += " " + local
			}
			if a.Detail != "" {
				line += " " + a.Detail
			}
			fmt.Fprintf(w, "  %s\n", line)
		}
	}
}

// printFollowUps prints one line per follow-up, and nothing without any.
func printFollowUps(w io.Writer, followUps []store.FollowUp) {
	if len(followUps) == 0 {
		return
	}
	fmt.Fprintln(w, "\nFollow-ups (non-blocking verifier findings)")
	for _, f := range followUps {
		_, local := store.SplitTaskID(f.TaskID)
		where := ""
		switch {
		case f.File != "" && f.Line != 0:
			where = fmt.Sprintf("%s:%d: ", f.File, f.Line)
		case f.File != "":
			where = f.File + ": "
		}
		fmt.Fprintf(w, "  %s  %s%s\n", local, where, strings.ReplaceAll(f.Issue, "\n", "\n    "))
	}
}

// maxDepsShown is how many dependencies the goal status table lists per task.
const maxDepsShown = 3

// depsColumn is a task's DEPENDS ON cell: at most maxDepsShown ids, then how many more.
func depsColumn(ids []string) string {
	if len(ids) <= maxDepsShown {
		return strings.Join(ids, ",")
	}
	return fmt.Sprintf("%s +%d more", strings.Join(ids[:maxDepsShown], ","), len(ids)-maxDepsShown)
}

// editTemp writes data to a new temporary file named after prefix, runs $EDITOR (default vi)
// on it and returns the file's path. The file is kept when the editor succeeds, so the caller
// can report it or remove it; when the editor fails the file is removed.
func editTemp(ctx context.Context, env Env, prefix string, data []byte) (string, error) {
	f, err := os.CreateTemp("", prefix+"-*.json")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if _, err := f.Write(append(data, '\n')); err != nil {
		f.Close()
		os.Remove(path)
		return "", err
	}
	if err := f.Close(); err != nil {
		os.Remove(path)
		return "", err
	}
	editor := env.getenv("EDITOR")
	if editor == "" {
		editor = "vi"
	}
	cmd := exec.CommandContext(ctx, "sh", "-c", editor+` "$1"`, "sh", path)
	cmd.Dir = env.Dir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		os.Remove(path)
		return "", fmt.Errorf("editor %q failed: %w", editor, err)
	}
	return path, nil
}
