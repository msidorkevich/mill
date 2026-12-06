package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
)

const (
	keepUsage       = "Usage: mill keep [<goal>] [--watch] [--interval 5m] [--combined] [--json]"
	keepMinInterval = 10 * time.Second
)

type keepOpts struct {
	goal     string
	combined bool
	asJSON   bool
}

func runKeep(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "keep")
	watch := fs.Bool("watch", false, "repeat every --interval until interrupted")
	interval := fs.Duration("interval", 5*time.Minute, "time between passes with --watch (at least 10s)")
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
	for {
		// Each pass looks git up afresh: remotes and identities may change between passes.
		code, busy := keepOnce(gitx.WithCache(ctx, gitx.NewCache()), env, o)
		if code != ExitOK {
			if *watch && ctx.Err() != nil {
				return ExitOK
			}
			return code
		}
		if !*watch {
			if busy {
				return ExitError
			}
			return ExitOK
		}
		if goal != "" {
			landed, err := watchPublishedLanded(ctx, env, goal)
			if err != nil {
				if ctx.Err() != nil {
					return ExitOK
				}
				fmt.Fprintf(env.Stderr, "mill keep: read goal %s: %v; run `mill keep %s --watch` again\n", goal, err, goal)
				return ExitError
			}
			if landed {
				fmt.Fprintf(env.Stdout, "Landed: %s\n", goal)
				return ExitOK
			}
		}
		if !env.keepWait(ctx, *interval) || ctx.Err() != nil {
			return ExitOK
		}
	}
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

// keepOnce runs one pass and prints its result; busy reports whether it left tasks alone
// because they are being worked on. It takes no run lock: the keeper claims each task it
// changes.
func keepOnce(ctx context.Context, env Env, o keepOpts) (code int, busy bool) {
	fail := func(err error) (int, bool) {
		fmt.Fprintf(env.Stderr, "mill keep: %v\n", err)
		return ExitError, false
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()
	if hookEnvPreflight(env, "keep", cfg) {
		return ExitError, false
	}

	if o.goal != "" {
		if _, err := s.GetGoal(ctx, o.goal); err != nil {
			if other := (*store.OtherRepoError)(nil); errors.As(err, &other) {
				return fail(err)
			}
			goals, lerr := s.ListGoals(ctx)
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

	// With --json, stdout holds only the document; progress goes to stderr.
	var progress io.Writer = env.Stdout
	if o.asJSON {
		progress = env.Stderr
	}

	out := &lockedWriter{w: progress}
	p, err := newPipeline(env, "keep", paths, cfg, "", s, out)
	if err != nil {
		return fail(err)
	}
	p.MaxParallelGates = cfg.MaxParallelGates
	ko := keeper.Options{Store: s, Cfg: cfg, Paths: paths, Host: p.Host, Pipeline: p, Goal: o.goal, Out: out, Stderr: env.Stderr, Force: o.combined, MaxParallelGates: cfg.MaxParallelGates}

	var kres *keeper.Result
	if o.combined {
		if err := gitx.Fetch(ctx, paths.Root, cfg.Remote); err != nil {
			return fail(fmt.Errorf("fetch %s: %w", cfg.Remote, err))
		}
	} else {
		r, err := keeper.Pass(ctx, ko)
		if err != nil {
			return fail(err)
		}
		kres = &r
		busy = len(r.Busy)+len(r.Sync.Busy) > 0
	}
	// Combined returns without running when fewer than two branches are ready.
	cres, err := keeper.Combined(ctx, ko)
	if err != nil {
		return fail(err)
	}
	if o.asJSON {
		return encodeJSON(env, "mill keep", keepDoc{Schema: schemaKeep, Keeper: kres, Combined: &cres}), busy
	}
	printKeep(env.Stdout, kres, cres)
	if kres != nil {
		var published []string
		for _, p := range append(append([]syncer.Republished{}, kres.Sync.Republished...), kres.Republished...) {
			published = append(published, p.TaskID)
		}
		for _, p := range kres.Queue.Published {
			published = append(published, p.TaskID)
		}
		hint, err := stackedPRHint(ctx, s, cfg.BaseBranch, published)
		if err != nil {
			return fail(err)
		}
		if hint != "" {
			fmt.Fprintln(env.Stdout, hint)
		}
	}
	return ExitOK, busy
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
	empty := true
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
	var blocked bool
	if r != nil {
		var landed, rebased, republished, blockedL, queued, waiting []string
		for _, l := range r.Sync.Landed {
			landed = append(landed, fmt.Sprintf("%s  %s in %s", l.TaskID, l.Method, short(l.Commit)))
		}
		for _, x := range r.Rebased {
			rebased = append(rebased, fmt.Sprintf("%s  onto %s (%s)", x.TaskID, x.Onto, short(x.OntoSHA)))
		}
		for _, p := range r.Republished {
			republished = append(republished, fmt.Sprintf("%s  %s at %s%s", p.TaskID, p.Ref, short(p.SHA), newPRNote(p)))
		}
		for _, b := range r.Blocked {
			blockedL = append(blockedL, fmt.Sprintf("%s  %s", b.TaskID, strings.ReplaceAll(b.Reason, "\n", "\n    ")))
		}
		for _, p := range r.Queue.Published {
			queued = append(queued, fmt.Sprintf("%s  %s at %s", p.TaskID, p.Ref, short(p.SHA)))
		}
		for _, q := range r.Queue.Waiting {
			waiting = append(waiting, fmt.Sprintf("%s  %s", q.TaskID, strings.ReplaceAll(q.Reason, "\n", "\n    ")))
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
		if ci := append(append([]cistatus.Change{}, r.Sync.CI...), r.CI...); len(ci) > 0 {
			empty = false
			printCI(w, ci)
		}
		if busy := append(append([]syncer.Busy{}, r.Sync.Busy...), r.Busy...); len(busy) > 0 {
			empty = false
			printBusy(w, busy, "mill keep")
		}
	}
	cachedNote := ""
	if c.Cached {
		cachedNote = " (cached: nothing changed since the last check)"
	}
	switch {
	case c.Ran && len(c.Stopped) > 0:
		// No verdict: a ready branch merged during the check, so nothing is red.
		empty = false
		fmt.Fprintf(w, "Combined check: stopped (%s merged during the check; the next pass rechecks).\n", strings.Join(c.Stopped, ", "))
	case c.Ran && c.Passed:
		empty = false
		fmt.Fprintf(w, "Combined check: passed (%d branches merged: %s)%s.\n", len(c.Branches), strings.Join(c.Branches, ", "), cachedNote)
	case c.Ran && c.Culprit != "":
		empty = false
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
		empty = false
		fmt.Fprintf(w, "Combined check: failed%s.\n", cachedNote)
	}
	if empty {
		fmt.Fprintln(w, "Nothing to do.")
		return
	}
	if !c.Ran {
		fmt.Fprintln(w, "Combined check: not run (fewer than two branches are ready).")
	}
	if blocked {
		fmt.Fprintln(w, "\nNext: inspect blocked tasks with `mill task show <id>`.")
	}
}
