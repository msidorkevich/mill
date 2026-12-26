package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
)

const (
	keepUsage       = "Usage: mill keep [<goal>] [--watch] [--interval 1m] [--combined] [--json]"
	keepMinInterval = 10 * time.Second
)

type keepOpts struct {
	goal     string
	combined bool
	asJSON   bool
	// retryHeld retries the tasks whose flaky fix landed after the pass
	// (retryLandedFlakyHolds); a watch does it when each pass ends instead.
	retryHeld bool
	// step, when set, is the keeper.Options.Step of the pass (the watch's stepFunc).
	step func(step, waitsOn string)
	// hold, when set, is the combined check's hold, kept across the passes of a watch so each
	// hold is reported once; nil makes the pass a hold of its own.
	hold *combinedHold
}

func runKeep(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "keep")
	watch := fs.Bool("watch", false, "repeat every --interval until interrupted")
	interval := fs.Duration("interval", time.Minute, "time between passes, and between CI polls, with --watch (at least 10s)")
	combined := fs.Bool("combined", false, "only fetch and run the combined check (no rebases)")
	asJSON := fs.Bool("json", false, "print one JSON document per pass")
	var goal string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		goal, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flagErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if fs.NArg() > 1 || (fs.NArg() == 1 && goal != "") {
		fmt.Fprintf(env.Stderr, "mill keep: unexpected arguments: %s\n%s\n", strings.Join(fs.Args(), " "), keepUsage)
		return ExitUsage
	}
	if fs.NArg() == 1 {
		goal = fs.Arg(0)
	}
	if *interval < keepMinInterval {
		fmt.Fprintf(env.Stderr, "mill keep: --interval %s is too short; use at least %s\n%s\n", *interval, keepMinInterval, keepUsage)
		return ExitUsage
	}
	o := keepOpts{goal: goal, combined: *combined, asJSON: *asJSON}
	if !*watch {
		// A watch retries the tasks whose flaky fix landed when each pass ends (passEnded).
		o.retryHeld = true
		// Each pass looks git up afresh: remotes and identities may change between passes.
		code, busy, _, _ := keepOnce(gitx.WithCache(ctx, gitx.NewCache()), env, o)
		if code == ExitOK && busy {
			return ExitError
		}
		return code
	}
	all := goal == "" && !o.combined && !o.asJSON
	ops, err := startWatchOps(ctx, env, goal, all)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill keep: %v\n", err)
		return ExitError
	}
	if ops != nil {
		defer ops.s.Close()
	}
	code := keepWatchLoop(ctx, env, o, *interval, all)
	if ops != nil {
		recordKilled(ctx, env, ops.s, "keep", ops.goals)
	}
	return code
}

// watchOps is the store and the goals a `mill keep --watch` records its operator actions on.
type watchOps struct {
	s     *store.Store
	goals []string
}

// startWatchOps records the start of `mill keep --watch` of goal ("" for every goal; all when
// the watch of every goal runs) for each goal with unfinished work, and returns them with the
// store to record a kill in; the caller closes it. It is nil when nothing is recorded: mill
// itself runs the watch (origin auto), or all and another process already watches the
// repository, so this one does not start.
func startWatchOps(ctx context.Context, env Env, goal string, all bool) (*watchOps, error) {
	if opsOrigin(env) == store.OpOriginAuto {
		return nil, nil
	}
	paths, _, s, err := openProject(ctx, env)
	if err != nil {
		return nil, err
	}
	if _, ok, err := runningScheduler(paths); err != nil || ok {
		s.Close()
		return nil, err // the watch itself says so and does not start
	}
	if all {
		ws, err := s.KeeperWatches(ctx)
		if err != nil {
			s.Close()
			return nil, err
		}
		if _, ok := watchedBy(ws, paths.Root); ok {
			s.Close()
			return nil, nil
		}
	}
	ops := &watchOps{s: s, goals: runOpsGoals(ctx, env, s, "keep", goal, unfinishedWork)}
	recordRunOps(ctx, env, s, "keep", store.OpWatchStart, ops.goals)
	return ops, nil
}

// keepWatchLoop runs `mill keep --watch` with o every interval: the watch of every goal when
// all is set, otherwise the watch of o.goal (or of the combined check, or with JSON output).
func keepWatchLoop(ctx context.Context, env Env, o keepOpts, interval time.Duration, all bool) int {
	goal := o.goal
	if all {
		return keepWatchAll(ctx, env, interval)
	}
	w, paths, code := startKeepWatchOf(ctx, env, goal)
	if w == nil {
		return code
	}
	defer w.s.Close()
	if o.asJSON {
		w.progress = env.Stderr // stdout holds only the JSON documents
	}
	o.step = w.stepFunc(ctx) // each pass records its step on the watch's record
	// One hold for all passes, so each hold is reported once and a sleep between passes seen.
	var progress io.Writer = env.Stdout
	if o.asJSON {
		progress = env.Stderr
	}
	o.hold = newCombinedHold(context.WithoutCancel(ctx), w.s, paths.Root, progress)
	// CI is polled and green PRs marked ready on a loop of their own, so a long combined check
	// of a pass never delays them.
	ciOut := w.progress
	if ciOut == nil {
		ciOut = env.Stdout
	}
	stopCI := startKeepCIPoll(ctx, env, ciOut, w.s, paths, goal, interval)
	defer stopCI()
	for {
		if stop, code := schedulerTookOver(ctx, env, paths, w, nil); stop {
			return code
		}
		if !w.passStarted(ctx) {
			return ExitError
		}
		// Each pass looks git up afresh: remotes and identities may change between passes.
		code, _, actions, passErr := keepOnce(gitx.WithCache(ctx, gitx.NewCache()), env, o)
		if code != ExitOK {
			if ctx.Err() != nil {
				return w.finish(ctx, actions, passErr, watchInterrupted, ExitOK)
			}
			return w.finish(ctx, actions, passErr, watchPassFailed, code)
		}
		if goal != "" {
			landed, err := watchPublishedLanded(ctx, env, goal)
			if err != nil {
				if ctx.Err() != nil {
					return w.finish(ctx, actions, nil, watchInterrupted, ExitOK)
				}
				fmt.Fprintf(env.Stderr, "mill keep: read goal %s: %v; run `mill keep %s --watch` again\n", goal, err, goal)
				return w.finish(ctx, actions, err, watchPassFailed, ExitError)
			}
			if landed {
				fmt.Fprintf(env.Stdout, "Landed: %s\n", goal)
				return w.finish(ctx, actions, nil, watchLanded, ExitOK)
			}
		}
		end := env.now()
		if !w.passEnded(ctx, end, actions, nil, end.Add(interval)) {
			return ExitError
		}
		if !env.keepWait(ctx, interval) || ctx.Err() != nil {
			if !w.stop(ctx, watchInterrupted) {
				return ExitError
			}
			return ExitOK
		}
	}
}

// startKeepWatchOf opens the project's store and records the start of `mill keep --watch`
// of goal, with the project's paths. On failure, or when a scheduler watches the repository
// (it does not start then), it prints why and returns a nil watch and the exit code.
func startKeepWatchOf(ctx context.Context, env Env, goal string) (*keepWatch, project.Paths, int) {
	paths, _, s, err := openProject(ctx, env)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill keep: %v\n", err)
		return nil, paths, ExitError
	}
	if pid, ok, err := runningScheduler(paths); err != nil || ok {
		s.Close()
		return nil, paths, deferToScheduler(env, pid, err)
	}
	again := "mill keep --watch"
	if goal != "" {
		again = "mill keep " + goal + " --watch"
	}
	w := startKeepWatch(ctx, env, s, "keep", paths.Root, goal, again)
	if w == nil {
		s.Close()
		return nil, paths, ExitError
	}
	return w, paths, ExitOK
}

// watchPublishedLanded reports whether goal has landed, reading it after a keeper pass.
func watchPublishedLanded(ctx context.Context, env Env, goal string) (bool, error) {
	_, _, s, err := openProject(ctx, env)
	if err != nil {
		return false, err
	}
	defer s.Close()
	g, err := s.GetGoal(ctx, goal)
	if err != nil {
		return false, err
	}
	return g.Status == store.GoalLanded, nil
}

// keepSession is an opened project with the keeper options of one `mill keep` pass. The
// single-goal pass and the watch of every goal share it.
type keepSession struct {
	paths project.Paths
	cfg   config.Config
	s     *store.Store
	ko    keeper.Options
	// hold, when set, defers the combined check while the host is held (combinedHold).
	hold *combinedHold
}

// openKeepSession opens the project, checks hook_env and builds the pipeline of a keeper pass
// of command who ("keep"), sending progress to progress. On failure it prints what failed and
// returns the error; the caller closes the session's store otherwise.
func openKeepSession(ctx context.Context, env Env, who string, progress io.Writer) (*keepSession, error) {
	paths, cfg, s, err := openKeepProject(ctx, env)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: %v\n", who, err)
		return nil, err
	}
	if hookEnvPreflight(env, who, cfg) {
		s.Close()
		return nil, errors.New("hook_env names variables that are not set in this shell; export them before running mill")
	}
	out := &lockedWriter{w: progress}
	p, err := newPipeline(env, who, paths, cfg, "", s, out)
	if err != nil {
		fmt.Fprintf(env.Stderr, "mill %s: %v\n", who, err)
		s.Close()
		return nil, err
	}
	p.MaxParallelGates = cfg.MaxParallelGates
	return &keepSession{paths: paths, cfg: cfg, s: s, ko: keeper.Options{Store: s, Cfg: cfg, Paths: paths, Host: p.Host, Pipeline: p,
		Out: out, Stderr: env.Stderr, MaxParallelGates: cfg.MaxParallelGates, Sleep: env.FetchSleep}}, nil
}

// keeperPassFn runs a keeper pass; tests replace it to make one goal's pass fail.
var keeperPassFn = keeper.Pass

// pass runs the keeper pass of goal ("" for every goal).
func (k *keepSession) pass(ctx context.Context, goal string) (keeper.Result, error) {
	ko := k.ko
	ko.Goal = goal
	return keeperPassFn(ctx, ko)
}

// combined runs the combined check over every ready branch; force runs it even when nothing
// changed since the last check. It returns without running when fewer than two branches are
// ready.
func (k *keepSession) combined(ctx context.Context, force bool) (keeper.CombinedResult, error) {
	ko := k.ko
	ko.Force = force
	if k.hold != nil {
		// Asked here first so a deferred check is reported once per hold, not on each pass.
		if reason, held := k.hold.hold(); held {
			return keeper.CombinedResult{Branches: []string{}, Deferred: reason}, nil
		}
		ko.Hold = k.hold.hold
	}
	return keeper.Combined(ctx, ko)
}

// prHint returns the stacked PR hint for the tasks r published ("" when none).
func (k *keepSession) prHint(ctx context.Context, r *keeper.Result) (string, error) {
	var published []string
	for _, p := range append(append([]syncer.Republished{}, r.Sync.Republished...), r.Republished...) {
		published = append(published, p.TaskID)
	}
	for _, p := range r.Queue.Published {
		published = append(published, p.TaskID)
	}
	return stackedPRHint(ctx, k.s, k.cfg.BaseBranch, published)
}

// keepOnce runs one pass and prints its result; busy reports whether it left tasks alone
// because they are being worked on. err is the error the pass failed with (already printed)
// and actions what it did, for the record of a watch. It takes no run lock: the keeper claims
// each task it changes.
func keepOnce(ctx context.Context, env Env, o keepOpts) (code int, busy bool, actions []string, err error) {
	// With --json, stdout holds only the document; progress goes to stderr.
	var progress io.Writer = env.Stdout
	if o.asJSON {
		progress = env.Stderr
	}
	k, err := openKeepSession(ctx, env, "keep", progress)
	if err != nil {
		return ExitError, false, nil, err
	}
	defer k.s.Close()
	k.ko.Step = o.step
	k.hold = o.hold
	if k.hold == nil {
		k.hold = newCombinedHold(context.WithoutCancel(ctx), k.s, k.paths.Root, progress)
	}
	var (
		kres *keeper.Result
		cres *keeper.CombinedResult
	)
	fail := func(ferr error) (int, bool, []string, error) {
		fmt.Fprintf(env.Stderr, "mill keep: %v\n", ferr)
		return ExitError, false, keepActions(k.cfg, kres, cres), ferr
	}

	if o.goal != "" {
		if _, err := k.s.GetGoal(ctx, o.goal); err != nil {
			if other := (*store.OtherRepoError)(nil); errors.As(err, &other) {
				return fail(err)
			}
			goals, lerr := k.s.ListGoals(ctx)
			if lerr != nil {
				return fail(lerr)
			}
			ids := make([]string, 0, len(goals))
			for _, g := range goals {
				ids = append(ids, g.ID)
			}
			list := "none yet (create one with `mill plan`)"
			if len(ids) > 0 {
				list = strings.Join(ids, ", ")
			}
			return fail(fmt.Errorf("unknown goal %q; existing goals: %s", o.goal, list))
		}
	}

	var c keeper.CombinedResult
	deferred := false
	if o.combined {
		// A held check fetches nothing: it is deferred before the fetch.
		if reason, held := k.hold.hold(); held {
			c, deferred = keeper.CombinedResult{Branches: []string{}, Deferred: reason}, true
		} else if err := gitx.Fetch(ctx, k.paths.Root, k.cfg.Remote); err != nil {
			return fail(fmt.Errorf("fetch %s: %w", k.cfg.Remote, err))
		}
	} else {
		r, err := k.pass(ctx, o.goal)
		if err != nil {
			return fail(err)
		}
		kres = &r
		busy = len(r.Busy)+len(r.Sync.Busy) > 0
	}
	if !deferred {
		c, err = k.combined(ctx, o.combined)
		if err != nil {
			return fail(err)
		}
	}
	cres = &c
	if o.retryHeld {
		// A fix goal the pass landed releases the tasks held for its flake.
		if err := retryLandedFlakyHolds(ctx, env, k.s, k.cfg, k.paths, "keep", progress); err != nil {
			return fail(err)
		}
	}
	if o.asJSON {
		if code := encodeJSON(env, "mill keep", keepDoc{Schema: schemaKeep, Keeper: kres, Combined: cres}); code != ExitOK {
			return code, busy, keepActions(k.cfg, kres, cres), errors.New("encode the mill keep JSON document failed")
		}
		return ExitOK, busy, keepActions(k.cfg, kres, cres), nil
	}
	printKeep(env.Stdout, kres, c)
	if kres != nil {
		hint, err := k.prHint(ctx, kres)
		if err != nil {
			return fail(err)
		}
		if hint != "" {
			fmt.Fprintln(env.Stdout, hint)
		}
	}
	return ExitOK, busy, keepActions(k.cfg, kres, cres), nil
}

// keepActions lists what a pass did, for the record of a watch: r is nil for a combined-only
// pass (or one that failed before the keeper pass ended), c nil when the combined step did
// not end.
func keepActions(cfg config.Config, r *keeper.Result, c *keeper.CombinedResult) []string {
	actions := []string{}
	if r != nil {
		actions = append(actions, "checked merges")
		if len(r.CI)+len(r.Sync.CI) > 0 || strings.TrimSpace(cfg.Status) != "" {
			actions = append(actions, "polled CI")
		}
		for _, a := range []struct {
			did string
			n   int
		}{
			{"restacked", len(r.Sync.Restacked) + len(r.Rebased)},
			{"resolved", len(r.ResolvedRerere) + len(r.ResolvedAgent)},
			{"fixed", len(r.Fixed)},
			{"re-published", len(r.Sync.Republished) + len(r.Republished)},
			{"published", len(r.Queue.Published)},
			{"re-ran CI", len(r.CIReruns)},
		} {
			if a.n > 0 {
				actions = append(actions, fmt.Sprintf("%s %d", a.did, a.n))
			}
		}
	}
	if c != nil && c.Deferred != "" {
		actions = append(actions, "combined check deferred")
	} else if c != nil && c.Ran {
		result := "failed"
		switch {
		case len(c.Stopped) > 0:
			result = "stopped"
		case c.Passed:
			result = "passed"
		}
		actions = append(actions, "combined check "+result)
	}
	return actions
}

// combinedVerdictLine is the one line that states a red combined check's verdict; empty when
// the result names none (a check recorded before verdicts were, without a partner).
func combinedVerdictLine(c keeper.CombinedResult) string {
	switch {
	case c.Verdict == "alone":
		return "red on top of its dependencies with the base"
	case c.Verdict == "pair" || (c.Verdict == "" && c.Partner != ""):
		return "partner: " + c.Partner
	case c.Verdict == "several":
		return "red only together with several of " + strings.Join(c.With, ", ") + ", never with one alone"
	}
	return ""
}

// keepHookRetryLine is the line that reports a publish hook the pass ran again.
func keepHookRetryLine(h keeper.HookRetry) string {
	if h.OK {
		return fmt.Sprintf("retried publish hook for %s: PR opened", h.TaskID)
	}
	return fmt.Sprintf("retried publish hook for %s: still failing: %s; run mill hook run %s", h.TaskID, h.Reason, h.TaskID)
}

func printKeep(w io.Writer, r *keeper.Result, c keeper.CombinedResult) {
	fmt.Fprintln(w)
	empty, blocked := printKeeperSections(w, r)
	printKeepTail(w, c, empty, blocked)
}

// printKeepTail prints the combined check's result and, after them, what to do next: "Nothing
// to do." when neither the keeper sections (empty) nor the check printed anything, and the
// hint for blocked tasks.
func printKeepTail(w io.Writer, c keeper.CombinedResult, empty, blocked bool) {
	if !printCombined(w, c) && empty {
		fmt.Fprintln(w, "Nothing to do.")
		return
	}
	if !c.Ran && c.Deferred == "" {
		fmt.Fprintln(w, "Combined check: not run (fewer than two branches are ready).")
	}
	if blocked {
		fmt.Fprintln(w, "\nNext: inspect blocked tasks with `mill task show <id>`.")
	}
}

// printKeeperSections prints what keeper pass r did (nothing for a nil r); empty reports that
// it printed nothing and blocked that tasks are blocked.
func printKeeperSections(w io.Writer, r *keeper.Result) (empty, blocked bool) {
	empty = true
	if r == nil {
		return empty, false
	}
	section := func(title string, lines []string) {
		if len(lines) == 0 {
			return
		}
		empty = false
		fmt.Fprintf(w, "%s:\n", title)
		for _, l := range lines {
			fmt.Fprintf(w, "  %s\n", l)
		}
	}
	var landed, rebased, republished, blockedL, queued, waiting []string
	for _, l := range r.Sync.Landed {
		line := fmt.Sprintf("%s  %s in %s", l.TaskID, l.Method, strx.ShortN(l.Commit, 10))
		if l.Note != "" {
			line += ": " + l.Note
		}
		landed = append(landed, line)
	}
	for _, x := range r.Rebased {
		rebased = append(rebased, fmt.Sprintf("%s  onto %s (%s)", x.TaskID, x.Onto, strx.ShortN(x.OntoSHA, 10)))
	}
	for _, p := range r.Republished {
		republished = append(republished, fmt.Sprintf("%s  %s at %s%s", p.TaskID, p.Ref, strx.ShortN(p.SHA, 10), newPRNote(p)))
	}
	for _, b := range r.Blocked {
		blockedL = append(blockedL, fmt.Sprintf("%s  %s", b.TaskID, strings.ReplaceAll(b.Reason, "\n", "\n    ")))
	}
	for _, p := range r.Queue.Published {
		queued = append(queued, fmt.Sprintf("%s  %s at %s", p.TaskID, p.Ref, strx.ShortN(p.SHA, 10)))
	}
	for _, q := range r.Queue.Waiting {
		waiting = append(waiting, fmt.Sprintf("%s  %s", q.TaskID, strings.ReplaceAll(q.Reason, "\n", "\n    ")))
	}
	// A fan-in task waiting for a parent to move is neither blocked nor a failure of the pass.
	for _, x := range append(append([]syncer.Waiting{}, r.Sync.Waiting...), r.Waiting...) {
		waiting = append(waiting, fmt.Sprintf("%s  %s; the next pass retries it", x.TaskID, strings.ReplaceAll(x.Reason, "\n", "\n    ")))
	}
	blocked = len(r.Blocked) > 0
	section("Landed", landed)
	section("Rebased", rebased)
	section("Resolved by rerere", r.ResolvedRerere)
	section("Resolved by agent", r.ResolvedAgent)
	section("Fixed", r.Fixed)
	var needsApproval []string
	for _, id := range r.NeedsApproval {
		needsApproval = append(needsApproval, fmt.Sprintf("%s  the fixer changed files; approve it again with `mill review approve %s`", id, id))
	}
	section("Needs approval", needsApproval)
	section("Republished", republished)
	section("Published from queue", queued)
	section("Waiting", waiting)
	section("Blocked", blockedL)
	for _, h := range r.HookRetries {
		empty = false
		fmt.Fprintln(w, keepHookRetryLine(h))
	}
	if len(r.Sync.Conflicting) > 0 {
		empty = false
		printConflicting(w, r.Sync.Conflicting)
	}
	if ci := append(append([]cistatus.Change{}, r.Sync.CI...), r.CI...); len(ci) > 0 {
		empty = false
		printCI(w, ci)
	}
	if busy := append(append([]syncer.Busy{}, r.Sync.Busy...), r.Busy...); len(busy) > 0 {
		empty = false
		printBusy(w, busy, "mill keep")
	}
	return empty, blocked
}

// printCombined prints the result of combined check c when it ran and reports whether it
// printed anything.
func printCombined(w io.Writer, c keeper.CombinedResult) bool {
	cachedNote := ""
	if c.Cached {
		cachedNote = " (cached: nothing changed since the last check)"
	}
	for _, l := range c.LeftOut {
		fmt.Fprintf(w, "Combined check: %s left out: %s.\n", l.Task, l.Reason)
	}
	switch {
	case c.Deferred != "":
		// Deferred while the host is held: combinedHold printed why, once per hold.
	case c.Ran && len(c.Stopped) > 0:
		// No verdict: a ready branch merged during the check, so nothing is red.
		fmt.Fprintf(w, "Combined check: stopped (%s merged during the check; the next pass rechecks).\n", strings.Join(c.Stopped, ", "))
	case c.Ran && c.Passed:
		fmt.Fprintf(w, "Combined check: passed (%d branches merged: %s)%s.\n", len(c.Branches), strings.Join(c.Branches, ", "), cachedNote)
	case c.Ran && c.Culprit != "":
		fmt.Fprintf(w, "Combined check: failed%s.\n  culprit: %s\n", cachedNote, c.Culprit)
		if v := combinedVerdictLine(c); v != "" {
			fmt.Fprintf(w, "  %s\n", v)
		}
		for i, p := range c.Probes {
			line := fmt.Sprintf("probe %d %s: %s", i+1, keeper.ProbeLabel(p.Branches), p.Result)
			if p.Note != "" {
				line += " (" + p.Note + ")"
			}
			fmt.Fprintf(w, "    %s\n", line)
		}
		if c.Failed != "" {
			fmt.Fprintf(w, "  failed: %s\n", strings.ReplaceAll(c.Failed, "\n", "\n    "))
		}
	case c.Ran:
		fmt.Fprintf(w, "Combined check: failed%s.\n", cachedNote)
	default:
		return len(c.LeftOut) > 0
	}
	return true
}
