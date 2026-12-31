package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/skiptest"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskspec"
)

func runTask(ctx context.Context, env Env, args []string) int {
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		w := env.Stderr
		code := ExitUsage
		if len(args) > 0 {
			w, code = env.Stdout, ExitOK
		}
		fmt.Fprintln(w, "Usage:")
		fmt.Fprintln(w, "  mill task run --file task.json [--retry]   run one task until verified, blocked or failed")
		fmt.Fprintln(w, "  mill task show <id> [--json]               show a task, its attempts, spend and findings")
		fmt.Fprintln(w, "  mill task list [--status S] [--all] [--json]  list current work first, then the 20 newest others (--all: every task, oldest first)")
		fmt.Fprintln(w, "  mill task edit <id> [--file spec.json]     change the spec of a pending, blocked or failed task (opens $EDITOR without --file)")
		fmt.Fprintln(w, "  mill task rebase [--no-resolve] <id>       move a pending, blocked or failed task's own commits onto its base's current tip; a conflict runs the resolver (--no-resolve: abort and list the conflicting files)")
		fmt.Fprintln(w, "  mill task retry <id>                       put one blocked or failed task back to pending; the rest of its goal stays as it is")
		fmt.Fprintln(w, "  mill task republish <id>                   push a published task again as a new commit of the same tree, so CI runs on it")
		fmt.Fprintln(w, "  mill task grant <id>                       grant a task its budget blocks one more attempt of its size and retry it")
		fmt.Fprintln(w, "  mill task drop <id> -m \"<why>\"   drop a blocked task, or a pending one that never ran; its goal can land without it")
		return code
	}
	switch args[0] {
	case "run":
		return runTaskRun(ctx, env, args[1:])
	case "show":
		return runTaskShow(ctx, env, args[1:])
	case "list":
		return runTaskList(ctx, env, args[1:])
	case "edit":
		return runTaskEdit(ctx, env, args[1:])
	case "rebase":
		return runTaskRebase(ctx, env, args[1:])
	case "drop":
		return runTaskDrop(ctx, env, args[1:])
	case "retry":
		return runTaskRetry(ctx, env, args[1:])
	case "republish":
		return runTaskRepublish(ctx, env, args[1:])
	case "grant":
		return runTaskGrant(ctx, env, args[1:])
	}
	fmt.Fprintf(env.Stderr, "mill task: unknown subcommand %q\n", args[0])
	return ExitUsage
}

// openProject finds the repository, loads its config and opens its store.
func openProject(ctx context.Context, env Env) (project.Paths, config.Config, *store.Store, error) {
	paths, err := project.FindContext(ctx, env.Dir)
	if err != nil {
		return paths, config.Config{}, nil, err
	}
	cfg, err := loadConfig(env, paths.Config)
	if err != nil {
		return paths, cfg, nil, err
	}
	s, err := openStore(ctx, env, paths, cfg)
	if err != nil {
		return paths, cfg, nil, err
	}
	return paths, cfg, s, nil
}

func runTaskRun(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task run")
	file := fs.String("file", "", "task file (JSON)")
	retry := fs.Bool("retry", false, "run a blocked or failed task again, with the spec from --file")
	hostFlag := hostFlagVar(fs)
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if !validHostFlag(env, "task run", *hostFlag) {
		return ExitUsage
	}
	if *file == "" {
		fmt.Fprintln(env.Stderr, "mill task run: --file is required")
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task run: %v\n", err)
		return ExitError
	}
	path := *file
	if !filepath.IsAbs(path) {
		path = filepath.Join(env.Dir, path)
	}
	spec, err := taskspec.Load(path)
	if err != nil {
		return fail(err)
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()

	// A live scheduler owns the repository: queue the task for it and wait for the result.
	pid, held, err := runlock.Held(paths.RunLock)
	if err != nil {
		return fail(err)
	}
	if held {
		return joinScheduler(ctx, env, paths, cfg, *hostFlag, s, spec, *retry, pid)
	}

	release, err := lockAndRecover(ctx, env, "task run", spec.ID, paths, s, cfg.Prices, cfg.Host.TmuxBin, cfg.Runner.AttemptTimeout.Duration)
	if err != nil {
		// A scheduler may have started between the probe and taking the lock.
		if pid, held, herr := runlock.Held(paths.RunLock); herr == nil && held {
			return joinScheduler(ctx, env, paths, cfg, *hostFlag, s, spec, *retry, pid)
		}
		return fail(err)
	}
	defer release()

	existing, err := s.GetTask(ctx, spec.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if *retry {
			return fail(fmt.Errorf("task %s does not exist yet; run it without --retry", spec.ID))
		}
		if err := s.CreateTask(ctx, spec); err != nil {
			return fail(err)
		}
	case err != nil:
		return fail(err)
	case !*retry:
		return fail(fmt.Errorf("task %s already exists (status %s); use --retry to run it again", spec.ID, existing.Status))
	case store.Done(existing.Status):
		return fail(fmt.Errorf("task %s is already %s; it cannot be run again", spec.ID, existing.Status))
	default:
		if existing.Status == store.TaskRunning {
			fmt.Fprintf(env.Stderr, "mill task run: %s was left running (mill stopped mid-run?); retrying\n", spec.ID)
		}
		if err := s.UpdateTaskSpec(ctx, spec); err != nil {
			return fail(err)
		}
	}

	return runTaskHere(ctx, env, paths, cfg, *hostFlag, s, spec.ID)
}

// runTaskHere runs the task in this process; the caller holds the run lock.
func runTaskHere(ctx context.Context, env Env, paths project.Paths, cfg config.Config, hostKind string, s *store.Store, id string) int {
	p, err := newPipeline(env, "task run", paths, cfg, hostKind, s, env.Stdout)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task run: %v\n", err)
		return ExitError
	}
	if moved, err := moveFlakyRetry(ctx, env, paths, cfg, s, p, id); err != nil {
		fmt.Fprintf(env.Stderr, "mill task run: %v\n", err)
		return ExitError
	} else if !moved {
		return ExitNotVerified
	}
	// The run holds the run lock, so it runs the gate commands queued while the task runs.
	gateCfg := cfg
	if hostKind != "" {
		gateCfg.Host.Kind = hostKind
	}
	gateHost, err := selectGateHost(env, paths, gateCfg)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task run: select the host of the gate: %v; check host.kind in the config\n", err)
		return ExitError
	}
	exec := &gatecmd.Executor{
		Deps: gatecmd.Deps{Store: s, Config: func() config.Config { return cfg }, Paths: paths, Host: gateHost,
			Now: env.now, Log: env.Stdout},
		Claimer: keeperWorkClaimer("task run"),
	}
	// An executor that fails ends the attempt too: no gate command queued after it would run.
	runCtx, stopRun := context.WithCancel(ctx)
	defer stopRun()
	exCtx, stopExec := context.WithCancel(ctx)
	execDone := make(chan error, 1)
	execEnd := make(chan struct{}) // closed when the executor returns: the pipeline's GateEnd
	p.GateEnd = execEnd
	go func() {
		err := exec.Run(exCtx)
		close(execEnd)
		if err != nil {
			stopRun()
		}
		execDone <- err
	}()
	out, err := p.Run(runCtx, id)
	stopExec()
	execErr := <-execDone
	if execErr != nil {
		if err != nil {
			fmt.Fprintf(env.Stderr, "mill task run: %v\n", err)
		}
		fmt.Fprintf(env.Stderr, "mill task run: the gate executor failed: %v; check that the mill database is readable and run the task again\n", execErr)
		return ExitError
	}
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task run: %v\n", err)
		return ExitError
	}
	if out.Status != store.TaskVerified {
		return ExitNotVerified
	}
	printReviewHint(ctx, env, s, id)
	return ExitOK
}

// moveFlakyRetry brings task id up to date with its base before it runs again after a flaky
// gate, as `mill run` does: the fix may have landed there. It reports whether the task may
// run; otherwise it has blocked the task with the reason, which is printed.
func moveFlakyRetry(ctx context.Context, env Env, paths project.Paths, cfg config.Config, s *store.Store, p *pipeline.Pipeline, id string) (bool, error) {
	if flaky, err := pipeline.FlakyBlockPending(ctx, s, id); err != nil || !flaky {
		return err == nil, err
	}
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return false, err
	}
	bc := retryBaseCheck{env: env, s: s, cfg: cfg, paths: paths, p: p, claimer: store.NewClaimer("task run"), out: env.Stdout}
	reason, err := bc.bringUpToDate(ctx, t)
	if err != nil {
		reason = fmt.Sprintf("bringing the task up to date before the retry failed: %v", err)
	}
	if reason == "" {
		return true, nil
	}
	if err := s.SetTaskStatus(context.WithoutCancel(ctx), id, store.TaskBlocked, store.PhaseGate, reason); err != nil {
		return false, err
	}
	fmt.Fprintf(env.Stdout, "%s: %s: %s\n", id, store.TaskBlocked, reason)
	return false, nil
}

func printReviewHint(ctx context.Context, env Env, s *store.Store, id string) {
	if br, err := s.GetBranch(ctx, id); err == nil {
		from := br.StartSHA
		if from == "" {
			from = br.BaseSHA
		}
		fmt.Fprintf(env.Stdout, "\nReview: git -C %s diff %s..%s\n", br.Worktree, strx.ShortN(from, 10), br.Name)
	}
}

// joinScheduler queues the task for the scheduler (pid) that holds the run lock and waits for
// its result. It never repairs interrupted state while the scheduler is live; when the
// scheduler stops before finishing the task, task run takes the lock and runs the task itself.
func joinScheduler(ctx context.Context, env Env, paths project.Paths, cfg config.Config, hostKind string, s *store.Store, spec taskspec.Spec, retry bool, pid int) int {
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task run: %v\n", err)
		return ExitError
	}
	existing, err := s.GetTask(ctx, spec.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		if retry {
			return fail(fmt.Errorf("task %s does not exist yet; run it without --retry", spec.ID))
		}
		if err := s.CreateTask(ctx, spec); err != nil {
			return fail(err)
		}
	case err != nil:
		return fail(err)
	case !retry:
		return fail(fmt.Errorf("task %s already exists (status %s); use --retry to run it again", spec.ID, existing.Status))
	case store.Done(existing.Status):
		return fail(fmt.Errorf("task %s is already %s; it cannot be run again", spec.ID, existing.Status))
	case existing.Status == store.TaskRunning:
		doing, err := runningDoing(ctx, s, existing)
		if err != nil {
			return fail(err)
		}
		return fail(fmt.Errorf("task %s is %s under the running scheduler (pid %d); wait for it to finish (follow it with `mill watch`), then retry", spec.ID, doing, pid))
	default:
		if err := s.UpdateTaskSpec(ctx, spec); err != nil {
			return fail(err)
		}
		if existing.Status != store.TaskPending {
			if err := s.SetTaskStatus(ctx, spec.ID, store.TaskPending, "", scheduler.ReasonRetry); err != nil {
				return fail(err)
			}
		}
	}
	fmt.Fprintf(env.Stdout, "queued %s; the running scheduler (pid %d) will run it\n", spec.ID, pid)

	for {
		if ctx.Err() != nil {
			break
		}
		t, err := s.GetTask(ctx, spec.ID)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			return fail(err)
		}
		if finalStatus(t.Status) {
			return printJoinedOutcome(ctx, env, s, t)
		}
		_, held, err := runlock.Held(paths.RunLock)
		if err != nil {
			return fail(err)
		}
		if !held {
			// The scheduler stopped without finishing the task: run it here.
			release, err := lockAndRecover(ctx, env, "task run", spec.ID, paths, s, cfg.Prices, cfg.Host.TmuxBin, cfg.Runner.AttemptTimeout.Duration)
			if err != nil {
				if _, h, herr := runlock.Held(paths.RunLock); herr == nil && h {
					continue // another scheduler took the lock first; it runs the task
				}
				return fail(err)
			}
			defer release()
			t, err := s.GetTask(ctx, spec.ID)
			if err != nil {
				return fail(err)
			}
			if finalStatus(t.Status) {
				return printJoinedOutcome(ctx, env, s, t)
			}
			fmt.Fprintf(env.Stdout, "the scheduler stopped before running %s; running it here\n", spec.ID)
			return runTaskHere(ctx, env, paths, cfg, hostKind, s, spec.ID)
		}
		select {
		case <-ctx.Done():
		case <-time.After(env.taskRunPoll()):
		}
	}
	fmt.Fprintf(env.Stderr, "mill task run: stopped waiting; %s stays queued and the running scheduler (pid %d) will still run it (see `mill task show %s`)\n", spec.ID, pid, spec.ID)
	return ExitError
}

// finalStatus reports whether a task has ended: verified (or later), blocked or failed.
func finalStatus(status string) bool {
	return store.Done(status) || status == store.TaskBlocked || status == store.TaskFailed
}

// runningDoing names what a running task is doing: its running attempt, or its phase.
func runningDoing(ctx context.Context, s *store.Store, t store.Task) (string, error) {
	attempts, err := s.Attempts(ctx, t.ID)
	if err != nil {
		return "", err
	}
	for i := len(attempts) - 1; i >= 0; i-- {
		if a := attempts[i]; a.Status == store.AttemptRunning {
			return fmt.Sprintf("running attempt %d (%s)", a.N, a.Role), nil
		}
	}
	if t.Phase != "" {
		return "running (" + t.Phase + ")", nil
	}
	return "running", nil
}

// printJoinedOutcome prints the result of a task another process ran, like the pipeline's
// outcome line, and returns task run's exit code for it.
func printJoinedOutcome(ctx context.Context, env Env, s *store.Store, t store.Task) int {
	u, err := s.TaskUsage(ctx, t.ID)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill task run: %v\n", err)
		return ExitError
	}
	total := fmt.Sprintf("%s tok, $%.2f", fmtInt(u.Tokens(budget.CountBillable)), u.CostUSD)
	if !store.Done(t.Status) {
		fmt.Fprintf(env.Stdout, "%s: %s: %s (task total %s)\n", t.ID, t.Status, t.Reason, total)
		return ExitNotVerified
	}
	head := ""
	if br, err := s.GetBranch(ctx, t.ID); err == nil {
		head = " at " + strx.ShortN(br.HeadSHA, 10)
	}
	fmt.Fprintf(env.Stdout, "%s: %s%s (task total %s)\n", t.ID, t.Status, head, total)
	printReviewHint(ctx, env, s, t.ID)
	return ExitOK
}

// lockAndRecover takes the run lock and repairs what a killed run left behind. Call release
// when the run ends. The lock records task as the run's scope.
func lockAndRecover(ctx context.Context, env Env, name, task string, paths project.Paths, s *store.Store, prices map[string]price.Rates, tmuxBin string, attemptTimeout time.Duration) (release func(), err error) {
	lock, err := runlock.AcquireScoped(paths.RunLock, runlock.Scope{Task: task})
	if err != nil {
		return nil, err
	}
	release = func() {
		if err := lock.Release(); err != nil {
			fmt.Fprintf(env.Stderr, "mill %s: %v\n", name, err)
		}
	}
	if err := killLeftoverWorkers(ctx, env.Stdout, s, hostWindows{runs: paths.Runs, lookPath: env.lookPath, tmuxBin: tmuxBin, attemptTimeout: attemptTimeout}); err != nil {
		release()
		return nil, err
	}
	usage, err := interruptedUsage(ctx, env.Stdout, s, prices)
	if err != nil {
		release()
		return nil, err
	}
	tasks, attempts, err := s.RecoverInterrupted(ctx, usage)
	if err != nil {
		release()
		return nil, err
	}
	if tasks > 0 || attempts > 0 {
		fmt.Fprintf(env.Stdout, "recovered %d interrupted task(s) and %d running attempt(s) from a previous run\n", tasks, attempts)
	}
	return release, nil
}

// interruptedUsage reads the raw stream of every recoverable running attempt (its task holds
// no live claim) that has one and returns the usage to record when the attempts are
// abandoned. Each stream is parsed by the parser of the runner that wrote it (see
// usageParser). Streams without a reported cost get an estimated one. It prints what was
// recovered.
func interruptedUsage(ctx context.Context, out io.Writer, s *store.Store, prices map[string]price.Rates) (map[int64]store.AbandonedUsage, error) {
	running, err := s.RecoverableAttempts(ctx)
	if err != nil {
		return nil, err
	}
	usage := map[int64]store.AbandonedUsage{}
	var total budget.Usage
	for _, a := range running {
		if a.LogPath == "" {
			continue
		}
		if _, err := os.Stat(a.LogPath); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			return nil, fmt.Errorf("recover usage of %s attempt %d: %w", a.TaskID, a.N, err)
		}
		u, model, finished, err := usageParser(a.Runner)(a.LogPath)
		if err != nil {
			return nil, fmt.Errorf("recover usage of %s attempt %d: %w", a.TaskID, a.N, err)
		}
		if u == (budget.Usage{}) {
			continue
		}
		if model == "" {
			// codex and opencode streams name no model; estimate with the attempt's.
			model = a.Model
		}
		estimated := false
		if !finished {
			if usd, ok := price.Estimate(model, u, prices); ok {
				u.CostUSD, estimated = usd, true
			}
		}
		usage[a.ID] = store.AbandonedUsage{Usage: u, CostEstimated: estimated}
		total = total.Add(u)
	}
	if len(usage) > 0 {
		fmt.Fprintf(out, "recorded %s tokens (billable, ~$%.2f) from %d interrupted attempt(s)\n",
			fmtInt(total.Tokens(budget.CountBillable)), total.CostUSD, len(usage))
	}
	return usage, nil
}

// usageParser returns the raw stream parser of the runner named name, as recorded on the
// attempt: codex and opencode have their own; claude and an unknown runner (attempts recorded
// before the runner was) use the claude parser.
func usageParser(name string) func(path string) (budget.Usage, string, bool, error) {
	switch name {
	case "codex":
		return runner.UsageFromCodexStream
	case "opencode":
		return runner.UsageFromOpencodeStream
	}
	return runner.UsageFromStream
}

// newRunnersFn is newRunners; tests wrap it to count how often runners are built.
var newRunnersFn = newRunners

// newPipeline builds the pipeline from the project config: host, runner and agent env.
// hostKind overrides host.kind from the config when not empty.
func newPipeline(env Env, name string, paths project.Paths, cfg config.Config, hostKind string, s *store.Store, out io.Writer) (*pipeline.Pipeline, error) {
	p, _, err := newPipelineAllow(env, name, paths, cfg, hostKind, s, out)
	return p, err
}

// newPipelineAllow is newPipeline that also returns each role's agent env allow-list.
func newPipelineAllow(env Env, name string, paths project.Paths, cfg config.Config, hostKind string, s *store.Store, out io.Writer) (*pipeline.Pipeline, map[runner.Role][]string, error) {
	if hostKind == "" {
		hostKind = cfg.Host.Kind
	}
	h, _, err := host.Select(hostKind, host.Settings{
		TmuxBin: cfg.Host.TmuxBin, KeepFailed: cfg.Host.KeepFailed.Duration, RepoRoot: paths.Root, Out: env.Stderr,
		Workspace: cfg.Host.Workspace,
	}, env.getenv, env.lookPath)
	if err != nil {
		return nil, nil, err
	}
	r, allow, err := newRunnersFn(cfg, paths, h)
	if err != nil {
		return nil, nil, err
	}
	home := env.Home
	if home == "" {
		var err error
		if home, err = os.UserHomeDir(); err != nil {
			return nil, nil, err
		}
	}
	return &pipeline.Pipeline{
		Store: s, Runner: r, Host: h, Cfg: cfg, Paths: paths, Home: home,
		Out: out, AgentEnvAllow: unionEnvAllow(allow), RestackGate: publish.RestackGate,
	}, allow, nil
}

// ciView is a task's latest ci-status record as task show and review report it. Stale means
// the record is of another head than the published one.
type ciView struct {
	State  string             `json:"state"`
	SHA    string             `json:"sha"`
	URL    string             `json:"url"`
	Stale  bool               `json:"stale"`
	Checks []hook.StatusCheck `json:"checks"`
	// display is the CI column text (cistatus.Display); text only.
	display string
}

// loadCI reads the latest ci-status record of taskID and compares it with publishedSHA; nil
// when nothing is recorded.
func loadCI(ctx context.Context, s *store.Store, taskID, publishedSHA string) (*ciView, error) {
	rec, found, err := cistatus.Latest(ctx, s, taskID)
	if err != nil || !found {
		return nil, err
	}
	checks := rec.Checks
	if checks == nil {
		checks = []hook.StatusCheck{}
	}
	return &ciView{State: rec.State, SHA: rec.SHA, URL: rec.URL, Stale: rec.SHA != publishedSHA, Checks: checks,
		display: cistatus.Display(rec, found, publishedSHA)}, nil
}

// printCIBlock prints the CI block of task show and review show: the state (or stale), the sha,
// the url and each failing check with its url. Nothing when no CI status is recorded.
func printCIBlock(w io.Writer, ci *ciView) {
	if ci == nil {
		return
	}
	fmt.Fprintln(w, "\nCI:")
	fmt.Fprintf(w, "  state  %s\n", ci.display)
	fmt.Fprintf(w, "  sha    %s\n", strx.Short(ci.SHA))
	if ci.URL != "" {
		fmt.Fprintf(w, "  url    %s\n", ci.URL)
	}
	failing := cistatus.FailingChecks(cistatus.Record{Checks: ci.Checks})
	if len(failing) > 0 {
		fmt.Fprintln(w, "  failing checks:")
	}
	for _, c := range failing {
		line := "  " + c.Name
		if c.URL != "" {
			line += "  " + c.URL
		}
		fmt.Fprintln(w, line)
	}
}

// hookEvents are the hook events a task can run, in the order they are shown.
var hookEvents = []string{"publish", "update"}

// hookRun is the latest run of one hook, as task show and review show report it.
type hookRun struct {
	ExitCode   int       `json:"exit_code"`
	DurationMS int64     `json:"duration_ms"`
	TimedOut   bool      `json:"timed_out"`
	OutputTail string    `json:"output_tail"`
	At         time.Time `json:"at"`
}

// latestHookRuns returns the newest hook-run event of each hook event, keyed by event;
// events with no run are absent. evs are the task's events in seq order.
func latestHookRuns(evs []store.Event) (map[string]hookRun, error) {
	runs := map[string]hookRun{}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != hook.RunEvent {
			continue
		}
		var d struct {
			Event      string `json:"event"`
			ExitCode   int    `json:"exit_code"`
			DurationMS int64  `json:"duration_ms"`
			TimedOut   bool   `json:"timed_out"`
			OutputTail string `json:"output_tail"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return nil, fmt.Errorf("corrupt %s event %d: %w", hook.RunEvent, evs[i].Seq, err)
		}
		if !slices.Contains(hookEvents, d.Event) {
			continue
		}
		if _, seen := runs[d.Event]; seen {
			continue
		}
		runs[d.Event] = hookRun{ExitCode: d.ExitCode, DurationMS: d.DurationMS, TimedOut: d.TimedOut,
			OutputTail: d.OutputTail, At: evs[i].At}
	}
	if len(runs) == 0 {
		return nil, nil
	}
	return runs, nil
}

// printHookRuns prints one line per hook event that has a run, and nothing when none does.
func printHookRuns(w io.Writer, runs map[string]hookRun) {
	for _, event := range hookEvents {
		r, ok := runs[event]
		if !ok {
			continue
		}
		fmt.Fprintf(w, "  %s\n", hookRunLine(event, r))
	}
}

// hookRunLine describes one hook run: its outcome, duration and time, then the first line
// of its output tail when it did not succeed.
func hookRunLine(event string, r hookRun) string {
	outcome := "ok"
	switch {
	case r.TimedOut:
		outcome = "timed out"
	case r.ExitCode != 0:
		outcome = fmt.Sprintf("exit %d", r.ExitCode)
	}
	dur := (time.Duration(r.DurationMS) * time.Millisecond).Round(100 * time.Millisecond)
	line := fmt.Sprintf("hook %s: %s (%s, %s)", event, outcome, dur, r.At.Local().Format("2006-01-02 15:04"))
	if outcome != "ok" {
		if first := firstLine(r.OutputTail); first != "" {
			line += ": " + first
		}
	}
	return line
}

// firstLine returns the first non-blank line of s, trimmed.
func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		s = s[:i]
	}
	return strings.TrimSpace(s)
}

// latestSkippedTests returns the test skips recorded by the last skipped-tests event of a
// task (either the current kind or the older skipped_tests), nil when there is none. evs
// are the task's events in seq order.
func latestSkippedTests(evs []store.Event) ([]skiptest.Skip, error) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != pipeline.SkippedTestsEvent && evs[i].Kind != pipeline.OldSkippedTestsEvent {
			continue
		}
		var d struct {
			Skips []skiptest.Skip `json:"skips"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return nil, fmt.Errorf("corrupt %s event %d: %w", evs[i].Kind, evs[i].Seq, err)
		}
		return d.Skips, nil
	}
	return nil, nil
}

// printSkippedTests prints the skips a task added, one line each: "file:line  TestName  reason"
// when the skip's test name is known, "file:line  reason" otherwise. An empty reason is
// omitted, and nothing is printed when there are no skips.
func printSkippedTests(w io.Writer, skips []skiptest.Skip) {
	if len(skips) == 0 {
		return
	}
	fmt.Fprintf(w, "\nSkipped tests added (%d):\n", len(skips))
	for _, s := range skips {
		line := fmt.Sprintf("  %s:%d", s.File, s.Line)
		if s.Test != "" {
			line += "  " + s.Test
		}
		if s.Reason != "" {
			line += "  " + s.Reason
		}
		fmt.Fprintln(w, line)
	}
}

// depsAdded is one task-deps-added event: when the dependencies were added and their full ids.
type depsAdded struct {
	At    time.Time `json:"at"`
	Added []string  `json:"added"`
}

func runTaskShow(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task show")
	asJSON := fs.Bool("json", false, "print one JSON document")
	// Allow the id before or after flags.
	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flagErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	} else if fs.NArg() > 0 || id == "" {
		fmt.Fprintln(env.Stderr, "Usage: mill task show <id> [--json]")
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task show: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()

	v := taskView{Schema: schemaTask, RunsDir: filepath.Join(paths.Runs, id)}
	if v.Task, err = s.GetTask(ctx, id); err != nil {
		return fail(err)
	}
	if br, err := s.GetBranch(ctx, id); err == nil {
		v.Branch = &br
	}
	published := ""
	if v.Branch != nil {
		published = v.Branch.PublishedSHA
	}
	if v.CI, err = loadCI(ctx, s, id, published); err != nil {
		return fail(err)
	}
	if v.Attempts, err = s.Attempts(ctx, id); err != nil {
		return fail(err)
	}
	if v.Usage, err = s.TaskUsage(ctx, id); err != nil {
		return fail(err)
	}
	if v.Grants, err = grantViews(ctx, s, id); err != nil {
		return fail(err)
	}
	if !store.Done(v.Task.Status) {
		if v.Findings, err = pipeline.LastFindings(ctx, s, id); err != nil {
			return fail(err)
		}
	}
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return fail(err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == "task-verdict" {
			var d struct {
				Verdict json.RawMessage `json:"verdict"`
			}
			if json.Unmarshal(evs[i].Data, &d) == nil {
				v.Verdict = d.Verdict
			}
			break
		}
	}
	if v.NextModel, v.NextModelWhy, err = nextImplementerModel(cfg, v.Task, v.Attempts, evs); err != nil {
		return fail(err)
	}
	// An override is the only reason that does not name its source on its own.
	if v.NextModelWhy == "override" {
		v.NextModelWhy = "task override"
	}
	goalID, _ := store.SplitTaskID(id)
	if goalID != "" {
		if v.DependsOn, err = s.TaskDeps(ctx, id); err != nil {
			return fail(err)
		}
	}
	if v.SkippedTests, err = latestSkippedTests(evs); err != nil {
		return fail(fmt.Errorf("task %s: %w", id, err))
	}
	if v.Hooks, err = latestHookRuns(evs); err != nil {
		return fail(fmt.Errorf("task %s: %w", id, err))
	}
	for _, e := range evs {
		if e.Kind != "task-deps-added" {
			continue
		}
		var d struct {
			Added []string `json:"added"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fail(fmt.Errorf("task %s: bad task-deps-added event %d: %w", id, e.Seq, err))
		}
		added := make([]string, 0, len(d.Added))
		for _, l := range d.Added {
			added = append(added, store.TaskID(goalID, l))
		}
		v.DepsAdded = append(v.DepsAdded, depsAdded{At: e.At, Added: added})
	}

	if *asJSON {
		enc := json.NewEncoder(env.Stdout)
		enc.SetIndent("", "  ")
		if err := enc.Encode(newTaskCPUView(v)); err != nil {
			return fail(err)
		}
		return ExitOK
	}
	notes, err := attemptNotes(evs)
	if err != nil {
		return fail(fmt.Errorf("task %s: %w", id, err))
	}
	printTask(env, v, notes)
	return ExitOK
}

// attemptNotes returns the lines that tell about attempts whose outcome does not show in the
// attempts table: each attempt not counted toward max_attempts, and each worktree saved to a
// patch, in event order.
func attemptNotes(evs []store.Event) ([]string, error) {
	var notes []string
	for _, e := range evs {
		switch e.Kind {
		case "attempt-uncounted":
			var d store.AttemptUncountedData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return nil, fmt.Errorf("corrupt attempt-uncounted event %d: %w", e.Seq, err)
			}
			notes = append(notes, fmt.Sprintf("  attempt %d not counted toward max_attempts: %s", d.Attempt, d.Reason))
		case "worktree-saved":
			var d store.WorktreeSavedData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return nil, fmt.Errorf("corrupt worktree-saved event %d: %w", e.Seq, err)
			}
			notes = append(notes, fmt.Sprintf("  attempt %d ended with uncommitted changes, saved to %s (%d file(s))", d.Attempt, d.Patch, len(d.Files)))
		}
	}
	return notes, nil
}

// taskCPUView is the mill/task@1 document of mill task show --json: the taskView with the CPU
// time of each attempt and of the task added.
type taskCPUView struct {
	taskView
	// Attempts shadows taskView.Attempts: each attempt with its CPU time.
	Attempts []attemptCPUView `json:"attempts"`
	// CPUMS is the CPU time, in milliseconds, of the attempts that have a recorded one; null
	// when none has. CPUPartial is true when some attempt has none, so CPUMS is a lower bound.
	CPUMS      *int64 `json:"cpu_ms"`
	CPUPartial bool   `json:"cpu_partial"`
}

// attemptCPUView is an attempt and the CPU time it used in milliseconds, null when unknown.
type attemptCPUView struct {
	store.Attempt
	CPUMS *int64 `json:"cpu_ms"`
}

func newTaskCPUView(v taskView) taskCPUView {
	out := taskCPUView{taskView: v, Attempts: make([]attemptCPUView, 0, len(v.Attempts))}
	var total time.Duration
	known := 0
	for _, a := range v.Attempts {
		av := attemptCPUView{Attempt: a}
		if a.CPU != nil {
			ms := a.CPU.Milliseconds()
			av.CPUMS = &ms
			total += *a.CPU
			known++
		}
		out.Attempts = append(out.Attempts, av)
	}
	if known > 0 {
		ms := total.Milliseconds()
		out.CPUMS = &ms
	}
	out.CPUPartial = known < len(v.Attempts)
	return out
}

// fmtAttemptCPU is the CPU cell of an attempt: "1m12s CPU", or "-" when unknown.
func fmtAttemptCPU(cpu *time.Duration) string {
	if cpu == nil {
		return "-"
	}
	return cpu.Round(time.Second).String() + " CPU"
}

// fmtTaskCPU is the CPU total line of a task, marking a total that leaves out unknown runs.
func fmtTaskCPU(attempts []store.Attempt) string {
	var total time.Duration
	known := 0
	for _, a := range attempts {
		if a.CPU != nil {
			total += *a.CPU
			known++
		}
	}
	unknown := len(attempts) - known
	switch {
	case known == 0:
		return "-"
	case unknown > 0:
		return fmt.Sprintf("%s CPU (partial: %d of %d runs have no recorded CPU time)", total.Round(time.Second), unknown, len(attempts))
	}
	return total.Round(time.Second).String() + " CPU"
}

func runTaskList(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task list")
	asJSON := fs.Bool("json", false, "print one JSON document")
	status := fs.String("status", "", "only tasks with this status (running includes claimed tasks)")
	all := fs.Bool("all", false, "list every task, oldest first")
	if code, ok := parse(fs, args); !ok {
		return code
	}
	if *status != "" && !slices.Contains(store.TaskStatuses, *status) {
		fmt.Fprintf(env.Stderr, "mill task list: unknown status %q (valid: %s)\n", *status, strings.Join(store.TaskStatuses, ", "))
		return ExitUsage
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task list: %v\n", err)
		return ExitError
	}
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	opts := taskListOptions{Status: *status, All: *all, JSON: *asJSON}
	if err := renderTaskList(ctx, env.Stdout, s, opts, time.Now()); err != nil {
		return fail(err)
	}
	return ExitOK
}

// taskListRecent is how many tasks that are neither current nor blocked/failed the default
// task list shows.
const taskListRecent = 20

type taskListOptions struct {
	Status string // only tasks with this status; "running" includes claimed tasks
	All    bool   // every task oldest first, instead of current work first
	JSON   bool
}

// listedTask is a task list row: the task and the live claim on it, if any.
type listedTask struct {
	store.TaskSummary
	Claim *store.TaskClaim `json:"claim,omitempty"`
}

// renderTaskList writes the task list to w. By default it shows running and claimed tasks,
// then blocked and failed ones, then the taskListRecent newest others; opts.All and
// opts.JSON list every task oldest first. now is the clock for claim held times.
func renderTaskList(ctx context.Context, w io.Writer, s *store.Store, opts taskListOptions, now time.Time) error {
	summaries, err := s.TaskSummaries(ctx, "")
	if err != nil {
		return err
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return err
	}
	tasks := []listedTask{}
	for _, t := range summaries {
		lt := listedTask{TaskSummary: t}
		if c, ok := claims[t.ID]; ok {
			lt.Claim = &c
		}
		switch {
		case opts.Status == "":
		case opts.Status == store.TaskRunning && lt.Claim != nil:
		case t.Status != opts.Status:
			continue
		}
		tasks = append(tasks, lt)
	}

	if opts.JSON {
		enc := json.NewEncoder(w)
		enc.SetIndent("", "  ")
		doc := taskListDoc{schemaTaskList, tasks}
		return enc.Encode(doc)
	}
	if len(tasks) == 0 {
		_, err := fmt.Fprintln(w, "no tasks")
		return err
	}
	rows, hidden := tasks, 0
	if !opts.All {
		rows, hidden = currentFirst(tasks)
	}
	tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tATTEMPTS\tTOKENS\tCOST\tTITLE")
	for _, t := range rows {
		st := t.Status
		if t.Status == store.TaskCIGreen {
			wait, err := needs.MergeOrderWait(ctx, s, t.ID)
			if err != nil {
				return err
			}
			st = needs.CIGreenLabel(wait)
		}
		if t.Phase != "" {
			st += " (" + t.Phase + ")"
		}
		restack, err := restackWaitCell(ctx, s, t.ID)
		if err != nil {
			return err
		}
		st += restack
		// A running task claimed by mill run is already shown as running; the claim adds nothing.
		if c := t.Claim; c != nil && !(c.Command == "run" && t.Status == store.TaskRunning) {
			doing := c.Activity
			if doing == "" {
				doing = "mill " + c.Command
			}
			st += fmt.Sprintf(" (claimed: %s, held %s)", doing, fmtElapsed(now.Sub(c.ClaimedAt)))
		}
		fmt.Fprintf(tw, "%s\t%s\t%d\t%s\t%.2f\t%s\n", t.ID, st, t.Attempts,
			fmtInt(t.Usage.Tokens(budget.CountBillable)), t.Usage.CostUSD, t.Title)
	}
	if err := tw.Flush(); err != nil {
		return err
	}
	if hidden > 0 {
		_, err := fmt.Fprintf(w, "… %d older task(s) not shown; use --all\n", hidden)
		return err
	}
	return nil
}

// restackWaitCell is the status-column suffix of task id while it waits to restack:
// ", waiting to restack (parent <p>)", or without the parent when it has none. It is "" when
// the task does not wait.
func restackWaitCell(ctx context.Context, s *store.Store, id string) (string, error) {
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read %s for its restack wait: %w", id, err)
	}
	if t.RestackWait == "" {
		return "", nil
	}
	parent, err := needs.RestackParent(ctx, s, id)
	if err != nil {
		return "", err
	}
	if parent == "" {
		return ", waiting to restack", nil
	}
	return ", waiting to restack (parent " + parent + ")", nil
}

// currentFirst orders tasks (given oldest first) for the default list: running and claimed
// tasks, then blocked and failed ones, both oldest first, then the others newest first,
// keeping only the taskListRecent newest of those. It returns the rows and how many it left out.
func currentFirst(tasks []listedTask) ([]listedTask, int) {
	var current, stuck, rest []listedTask
	for _, t := range tasks {
		switch {
		case t.Status == store.TaskRunning || t.Claim != nil:
			current = append(current, t)
		case t.Status == store.TaskBlocked || t.Status == store.TaskFailed:
			stuck = append(stuck, t)
		default:
			rest = append(rest, t)
		}
	}
	slices.Reverse(rest)
	hidden := 0
	if len(rest) > taskListRecent {
		hidden = len(rest) - taskListRecent
		rest = rest[:taskListRecent]
	}
	return append(append(current, stuck...), rest...), hidden
}

// nextImplementerModel is the model, and why, that t's next implementer attempt would run on:
// the config's base model for t (Config.TaskModel), escalated one tier (Config.Escalate) for
// every earlier implementer attempt with findings recorded, as the pipeline picks it.
// An implementer on opencode or codex always runs on its configured model of that runner.
func nextImplementerModel(cfg config.Config, t store.Task, attempts []store.Attempt, evs []store.Event) (model, why string, err error) {
	switch role := string(runner.RoleImplementer); cfg.Runner.KindFor(role) {
	case "opencode":
		return cfg.Runner.Opencode.Models[role], "opencode model for " + role, nil
	case "codex":
		return cfg.Runner.Codex.Models[role], "codex model for " + role, nil
	}
	base, baseWhy := cfg.TaskModel(t.Size, t.Complexity, t.Model)
	if base == "" {
		return "", baseWhy, nil
	}
	withFindings := map[int]bool{}
	for _, ev := range evs {
		if ev.Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Attempt int `json:"attempt"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return "", "", fmt.Errorf("read the findings event %d of %s: %w", ev.Seq, t.ID, err)
		}
		withFindings[d.Attempt] = true
	}
	failed := map[int]bool{}
	last := 0
	for _, a := range attempts {
		if a.Role == store.RoleImplementer && withFindings[a.N] {
			failed[a.N] = true
			last = max(last, a.N)
		}
	}
	model = cfg.Escalate(base, len(failed))
	if model != base {
		return model, fmt.Sprintf("escalated after attempt %d failed", last), nil
	}
	return base, baseWhy, nil
}

func printTask(env Env, v taskView, notes []string) {
	w := env.Stdout
	t := v.Task
	fmt.Fprintf(w, "%s: %s\n", t.ID, t.Title)
	status := t.Status
	if t.Phase != "" {
		status += " (" + t.Phase + ")"
	}
	fmt.Fprintf(w, "  status    %s\n", status)
	if t.Reason != "" {
		fmt.Fprintf(w, "  reason    %s\n", t.Reason)
	}
	if t.RestackWait != "" {
		fmt.Fprintf(w, "Waiting: %s\n", t.RestackWait)
	}
	fmt.Fprintf(w, "  kind      %s, size %s\n", t.Kind, t.Size)
	complexity := t.Complexity
	if complexity == "" {
		complexity = "medium"
	}
	if t.ComplexityReason != "" {
		complexity += " (" + t.ComplexityReason + ")"
	}
	fmt.Fprintf(w, "  complexity  %s\n", complexity)
	model := v.NextModel
	if model == "" {
		model = "(none)"
	}
	fmt.Fprintf(w, "  model     %s (%s)\n", model, v.NextModelWhy)
	if len(v.DependsOn) > 0 {
		fmt.Fprintf(w, "  depends   %s\n", localIDs(v.DependsOn))
	}
	for _, da := range v.DepsAdded {
		fmt.Fprintf(w, "  dependencies added %s: %s\n", pipeline.FormatResetTime(da.At, time.Now()), localIDs(da.Added))
	}
	if b := v.Branch; b != nil {
		fmt.Fprintf(w, "  branch    %s (base %s @%s, head %s)\n", b.Name, b.Base, strx.ShortN(b.BaseSHA, 10), strx.ShortN(b.HeadSHA, 10))
		if b.Worktree != "" {
			fmt.Fprintf(w, "  worktree  %s\n", b.Worktree)
		}
	}
	estimated := false
	for _, a := range v.Attempts {
		estimated = estimated || a.CostEstimated
	}
	total := ""
	if estimated {
		total = " (includes estimated costs, marked ~)"
	}
	fmt.Fprintf(w, "  spend     %s tokens (billable), $%.2f%s\n", fmtInt(v.Usage.Tokens(budget.CountBillable)), v.Usage.CostUSD, total)
	for _, g := range v.Grants {
		fmt.Fprintf(w, "  grant     %s by %s (%s) at %s\n", fmtGrantLimits(budget.Limits{USD: g.USD, Tokens: g.Tokens}), g.GrantedBy, g.Origin, g.At.Local().Format("2006-01-02 15:04"))
	}
	fmt.Fprintf(w, "  cpu       %s\n", fmtTaskCPU(v.Attempts))
	fmt.Fprintf(w, "  runs      %s\n", v.RunsDir)
	printHookRuns(w, v.Hooks)

	if len(v.Attempts) > 0 {
		fmt.Fprintln(w, "\nAttempts:")
		tw := tabwriter.NewWriter(w, 2, 0, 2, ' ', 0)
		fmt.Fprintln(tw, "  #\trole\tmodel\treason\tstatus\tin\tout\tcache w/r\tcost\ttime\tcpu")
		for _, a := range v.Attempts {
			// The agent-reported duration when known, else the wall time.
			dur := "-"
			if a.EndedAt != nil || a.AgentDuration > 0 {
				dur = a.Duration().Round(time.Second).String()
			}
			mark := ""
			if a.CostEstimated {
				mark = "~"
			}
			fmt.Fprintf(tw, "  %d\t%s\t%s\t%s\t%s\t%s\t%s\t%s/%s\t%s$%.2f\t%s\t%s\n", a.N, a.Role, dash(a.Model), dash(a.ModelReason), a.Status,
				fmtInt(a.Usage.InputTokens), fmtInt(a.Usage.OutputTokens),
				fmtInt(a.Usage.CacheWriteTokens), fmtInt(a.Usage.CacheReadTokens), mark, a.Usage.CostUSD, dur, fmtAttemptCPU(a.CPU))
		}
		tw.Flush()
	}
	for _, n := range notes {
		fmt.Fprintln(w, n)
	}
	if len(v.Verdict) > 0 {
		var vd prompt.VerifierOutput
		if json.Unmarshal(v.Verdict, &vd) == nil {
			fmt.Fprintf(w, "\nLast verdict: %s: %s\n", vd.Verdict, vd.Summary)
		}
	}
	printCIBlock(w, v.CI)
	printSkippedTests(w, v.SkippedTests)
	if len(v.Findings) > 0 {
		fmt.Fprintln(w, "\nLast findings:")
		for _, f := range v.Findings {
			fmt.Fprintf(w, "  - %s\n", strings.ReplaceAll(f.String(), "\n", "\n    "))
		}
	}
}

// dash shows "-" for an empty value, such as a model recorded before models were stored.
func dash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

// localIDs joins the local part of each full task id with ", ".
func localIDs(ids []string) string {
	local := make([]string, 0, len(ids))
	for _, id := range ids {
		_, l := store.SplitTaskID(id)
		local = append(local, l)
	}
	return strings.Join(local, ", ")
}

func fmtInt(n int64) string {
	s := fmt.Sprint(n)
	var b strings.Builder
	for i, c := range s {
		if i > 0 && (len(s)-i)%3 == 0 {
			b.WriteByte(',')
		}
		b.WriteRune(c)
	}
	return b.String()
}

// killLeftoverWorkers kills the process groups of workers that outlived a killed mill and
// closes the herdr tabs or tmux windows they ran in, plus every one recorded under the runs
// directory whose recorded mill process is gone. A recorded process is only killed when it
// is alive, leads its own group and its command line contains the recorded command;
// anything else (gone, or pid reused) is left alone. Attempts of tasks a live mill process
// has claimed are not leftovers and are left alone too.
func killLeftoverWorkers(ctx context.Context, out io.Writer, s *store.Store, windows hostWindows) error {
	running, err := s.RecoverableAttempts(ctx)
	if err != nil {
		return err
	}
	for _, a := range running {
		if err := killLeftoverProcesses(ctx, out, s, a, windows.attemptTimeout); err != nil {
			return err
		}
		if err := closeRecordedTabs(out, windows, a); err != nil {
			return err
		}
	}
	return closeOrphanedTabs(out, windows)
}

// killLeftoverProcesses kills what is left of one running attempt's worker.
// attemptTimeout bounds how long after its recorded since time the attempt can have started
// processes when it has no ended_at; 0 leaves that unbounded.
func killLeftoverProcesses(ctx context.Context, out io.Writer, s *store.Store, a store.Attempt, attemptTimeout time.Duration) error {
	if err := killLeftoverGroup(ctx, out, s, a); err != nil {
		return err
	}
	return reapMarkedLeftovers(ctx, out, s, a, attemptTimeout)
}

// reapMarkedLeftovers kills every process that still carries the attempt's marker in its
// environment, then every process in the process groups recorded for the attempt that
// started while the attempt could have started it and that the attempt owns (it carries the
// marker, or descends from the recorded worker): what the worker started and left behind,
// wherever it runs. A group process that is not the attempt's (its group id was recycled)
// is left running. Attempts without a marker reap no group process and are left to
// killLeftoverGroup alone.
//
// Recovery can run hours after the crash, when a recorded group id may have been reused by
// a shell or program the user started since, so "started at or after since" is not enough.
// The window ends at the attempt's ended_at when one is recorded, else at since plus
// attemptTimeout (unbounded when 0), plus the reap grace; a group whose leader is alive and
// started outside the window is skipped whole.
func reapMarkedLeftovers(ctx context.Context, out io.Writer, s *store.Store, a store.Attempt, attemptTimeout time.Duration) error {
	groups, since, err := s.AttemptGroups(ctx, a.ID)
	if err != nil {
		return fmt.Errorf("check leftover processes started by %s attempt %d %s: %w; stop them by hand and retry", a.TaskID, a.N, a.Role, err)
	}
	var marked []host.Leftover
	if a.Marker != "" {
		marked, err = host.ReapMarked(a.Marker, host.ReapGrace, host.ReapPoll)
		if err != nil {
			return fmt.Errorf("kill leftover processes started by %s attempt %d %s: %w; stop them by hand and retry", a.TaskID, a.N, a.Role, err)
		}
	}
	var grouped []host.Leftover
	if len(groups) > 0 && a.Marker != "" {
		grouped, err = host.ReapAttemptGroupsWithin(groups, since, attemptWindowEnd(a, since, attemptTimeout), a.Marker, a.PID, host.ReapGrace, host.ReapPoll)
		if err != nil {
			return fmt.Errorf("kill leftover processes in the process groups of %s attempt %d %s: %w; stop them by hand and retry", a.TaskID, a.N, a.Role, err)
		}
	}
	killed := host.MergeLeftovers(marked, grouped)
	if len(killed) == 0 {
		return nil
	}
	pids := make([]int, len(killed))
	commands := make([]string, len(killed))
	found := make([]string, len(killed))
	for i, l := range killed {
		pids[i], commands[i], found[i] = l.PID, l.Command, l.Found
	}
	fmt.Fprintf(out, "%s a%d: killed %d leftover process(es) started by the attempt: %s\n", a.TaskID, a.N, len(killed), host.FormatLeftovers(killed))
	data := map[string]any{"n": a.N, "role": a.Role, "pids": pids, "commands": commands, "found": found}
	if _, err := s.AppendEvent(ctx, "leftover_killed", "", a.TaskID, data); err != nil {
		return fmt.Errorf("record leftover processes killed for %s attempt %d %s: %w; check the database and retry", a.TaskID, a.N, a.Role, err)
	}
	return nil
}

// attemptWindowEnd returns the latest time a process the attempt started can have started:
// its ended_at when recorded, else since plus attemptTimeout, plus the reap grace. With
// neither ended_at nor a timeout it is unbounded (the far future).
func attemptWindowEnd(a store.Attempt, since time.Time, attemptTimeout time.Duration) time.Time {
	switch {
	case a.EndedAt != nil:
		return a.EndedAt.Add(host.ReapGrace)
	case attemptTimeout > 0:
		return since.Add(attemptTimeout + host.ReapGrace)
	default:
		return time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)
	}
}

// killLeftoverGroup kills the recorded worker's process group, or what is left of it.
func killLeftoverGroup(ctx context.Context, out io.Writer, s *store.Store, a store.Attempt) error {
	if a.PID <= 0 {
		return nil
	}
	pgid, command, alive, err := host.ProcessInfo(a.PID)
	if err != nil {
		return fmt.Errorf("check leftover worker %d (%s attempt %d %s): %w; stop it by hand and retry", a.PID, a.TaskID, a.N, a.Role, err)
	}
	if !alive {
		// The recorded leader is gone, but the agent may have left children running in
		// its group (e.g. a test run started from its Bash tool). The group id is not
		// proof they are ours: if the whole group died and recovery runs much later, the
		// pid can be reused by an unrelated process that starts its own group and exits,
		// leaving members. What identifies the worker's children is the working
		// directory: the agent and what it starts run inside the task's worktree, so
		// only members whose cwd is inside it are killed, one by one.
		members, err := host.GroupMembers(a.PID)
		if err != nil {
			return fmt.Errorf("check leftover processes of worker %d (%s attempt %d %s): %w; stop them by hand and retry", a.PID, a.TaskID, a.N, a.Role, err)
		}
		if len(members) == 0 {
			return nil
		}
		worktree, err := taskWorktree(ctx, s, a.TaskID)
		if err != nil {
			return fmt.Errorf("check leftover processes of worker %d (%s attempt %d %s): %w; stop them by hand and retry", a.PID, a.TaskID, a.N, a.Role, err)
		}
		killed, left := 0, 0
		for _, m := range members {
			if worktree == "" || !insideDir(m, worktree) {
				left++
				continue
			}
			if err := host.KillProcess(m); err != nil {
				return fmt.Errorf("kill leftover process %d of worker %d (%s attempt %d %s): %w; stop it by hand and retry", m, a.PID, a.TaskID, a.N, a.Role, err)
			}
			killed++
		}
		if killed > 0 {
			fmt.Fprintf(out, "killed %d leftover process(es) of worker %d (%s attempt %d %s), whose agent had already exited\n", killed, a.PID, a.TaskID, a.N, a.Role)
		}
		if left > 0 {
			fmt.Fprintf(out, "left %d process(es) of group %d alone: not running inside the task's worktree\n", left, a.PID)
		}
		return nil
	}
	if pgid != a.PID || a.Command == "" || !strings.Contains(command, a.Command) {
		return nil
	}
	if err := host.KillGroup(pgid); err != nil {
		return fmt.Errorf("kill leftover worker %d (%s attempt %d %s): %w; stop it by hand and retry", a.PID, a.TaskID, a.N, a.Role, err)
	}
	fmt.Fprintf(out, "killed leftover worker %d (%s attempt %d %s)\n", a.PID, a.TaskID, a.N, a.Role)
	return nil
}

// taskWorktree returns the task's recorded worktree with symlinks resolved, or "" when the
// task has no recorded (or no longer existing) worktree.
func taskWorktree(ctx context.Context, s *store.Store, taskID string) (string, error) {
	b, err := s.GetBranch(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	if b.Worktree == "" {
		return "", nil
	}
	wt, err := filepath.EvalSymlinks(b.Worktree)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("resolve worktree %s: %w", b.Worktree, err)
	}
	return wt, nil
}

// insideDir reports whether pid's working directory is dir or below it. An unreadable
// working directory is not inside.
func insideDir(pid int, dir string) bool {
	cwd, err := host.ProcessCwd(pid)
	if err != nil {
		return false
	}
	if r, err := filepath.EvalSymlinks(cwd); err == nil {
		cwd = r
	}
	rel, err := filepath.Rel(dir, cwd)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// hostFlagVar registers --host, which overrides host.kind for one command.
func hostFlagVar(fs *flag.FlagSet) *string {
	return fs.String("host", "", "host for agent processes: auto, exec, herdr or tmux (default: host.kind from the config)")
}

func validHostFlag(env Env, name, v string) bool {
	switch v {
	case "", "auto", "exec", "herdr", "tmux":
		return true
	}
	fmt.Fprintf(env.Stderr, "mill %s: --host must be auto, exec, herdr or tmux, got %q\n", name, v)
	return false
}
