package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/integrate"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/syncer"
)

// CombinedResult is what one combined check found.
type CombinedResult struct {
	Ran      bool     `json:"ran"`      // false when fewer than two branches were ready
	Passed   bool     `json:"passed"`   // every ready branch merged together passes the gate
	Branches []string `json:"branches"` // the ready tasks, in merge order
	// Verdict is the search's single conclusion: "alone" (the culprit is red on top of its
	// dependencies with the base), "pair" (red only with Partner), "several" (red only with
	// several of the earlier branches, never with one alone) or "green". Empty when not run.
	Verdict string `json:"verdict"`
	Culprit string `json:"culprit,omitempty"`
	Partner string `json:"partner,omitempty"` // set for the pair verdict only
	// With are the other branches the culprit is red with: the partner for pair, the earlier
	// branches for several.
	With   []string `json:"with,omitempty"`
	Failed string   `json:"failed,omitempty"` // what failed in the probe that decided
	// Probes are the gate runs on merged states, in the order they ran.
	Probes []ProbeSummary `json:"probes"`
	Cached bool           `json:"cached"` // nothing changed since the last check; this is its result
	// Stopped lists the ready tasks, in merge order, that merged into the base during the
	// check, which then stopped without a verdict; the next pass checks again. It stays out
	// of the mill/keep@1 JSON document (whose schema is pinned elsewhere); the text output
	// and the stopped log line report it.
	Stopped []string `json:"-"`
	// LeftOut lists the ready branches the check did not merge because their parent landed and
	// they are not yet moved onto the base tip. Like Stopped it stays out of the JSON document.
	LeftOut []LeftOutBranch `json:"-"`
	// Deferred is why the check did not start, or stopped before a probe: the host was held
	// (Options.Hold), or a ready branch moved while a probe's gate was queued or ran, or was busy
	// or moved once it ended. Empty when it was not. Like Stopped it stays out of the JSON
	// document.
	Deferred string `json:"-"`
}

// LeftOutBranch is a ready branch a combined check left out, with the reason.
type LeftOutBranch struct {
	Task   string
	Reason string
}

// errCombinedStopped stops the search when a ready branch merged during the check: found
// between probes by stopIfMerged, or while a probe's gate is queued or runs by its watcher
// (watchMerges), which then ends the gate.
var errCombinedStopped = errors.New("combined check stopped: a ready branch merged during the check")

// errCombinedMoved stops the search when a ready branch moved since the check began: found by
// the watcher while a probe's gate is queued or runs, or by the probe once its gate ended and it
// claims its branches, which also finds a busy one. res.Deferred says which.
var errCombinedMoved = errors.New("combined check stopped: a ready branch changed during its probe")

// errCombinedHeld stops the search when Options.Hold reports the host held before a probe.
var errCombinedHeld = errors.New("combined check deferred: the host is held")

// held asks Options.Hold; a held host sets res.Deferred. Nil Hold is never held.
func (o Options) held(res *CombinedResult) bool {
	if o.Hold == nil {
		return false
	}
	reason, held := o.Hold()
	if !held {
		return false
	}
	if reason == "" {
		reason = "the host is held"
	}
	res.Deferred = reason
	return true
}

// ProbeSummary is one probe of a combined check.
type ProbeSummary struct {
	Branches []string `json:"branches"` // the merged tasks, in merge order; empty for the base alone
	Result   string   `json:"result"`   // "red" or "green": what the gate's first run reported
	// Note explains a red probe that did not count as red: "green on re-run" or "fails on
	// base too".
	Note string `json:"note,omitempty"`
}

// Probe notes.
const (
	noteRerunGreen = "green on re-run"
	noteOnBase     = "fails on base too"
)

// readyBranch is a verified or published task whose branch is gated at its head (see
// gatedAtHead).
type readyBranch struct {
	task store.Task
	br   store.Branch
}

// combined holds the state of one combined check.
type combined struct {
	Options
	wt     *integrate.Worktree // the throwaway worktree
	dir    string
	base   string // the remote base branch tip
	logDir string // absolute
	host   host.Host
	env    []string
	res    *CombinedResult
	n      int // the number of the current probe, counting from 1
	ready  []readyBranch
	// claimer holds the tasks of the current probe's branches while it acts on its result,
	// claimed lists them.
	claimer store.Claimer
	claimed []string

	// lastFetch is when the remote was last fetched; the caller fetched before the check. mu
	// guards it: a probe's merge watcher fetches from its own goroutine.
	mu        sync.Mutex
	lastFetch time.Time

	baseRan   bool
	baseRes   probeResult
	baseErr   error
	baseFails []string // the base's failing tests when it is red with known ones

	refs []string // the refs keeping the probes' merges (refs/mill/combined/<n>)
}

// probeResult is the outcome of the gate on one merged state.
type probeResult struct {
	red        bool // the gate failed, and so did its re-run
	rerunGreen bool // the gate failed and passed on re-run
	failed     string
	// tests are the failing tests, as "<command>: <test>"; known is false when a failing
	// command named none (or the state did not merge).
	tests []string
	known bool
	// tail is the last combinedTailLines lines of the output of the first failing command.
	tail string
}

// combinedTailLines is how many output lines of a red base the combined check's error shows.
const combinedTailLines = 20

// Combined merges every ready branch onto the remote base branch in a throwaway worktree and
// runs the gate there. When it is red it bisects the merge order for the culprit and looks for
// the earlier branch it conflicts with; such a pair is recorded as a combined-conflict event
// and in both tasks' reasons, without blocking either. A gate that cannot run is an error.
func Combined(ctx context.Context, o Options) (res CombinedResult, err error) {
	res = CombinedResult{Branches: []string{}}
	steps := &stepper{fn: o.Step}
	defer steps.finish()
	o.steps = steps
	if o.held(&res) {
		if o.Out != nil {
			fmt.Fprintf(o.Out, "combined check: deferred: %s\n", res.Deferred)
		}
		return res, nil
	}
	badGoals := map[string]bool{}
	ready, err := readyBranches(ctx, o, badGoals)
	if err != nil {
		return res, err
	}
	quiet := o
	quiet.Out = nil // logged below, after the busy branches
	if ready, res.LeftOut, err = leaveOutUnmoved(ctx, quiet, ready); err != nil {
		return res, err
	}
	res.Branches = []string{}
	for _, r := range ready {
		res.Branches = append(res.Branches, r.task.ID)
	}
	if len(ready) < 2 {
		for _, l := range res.LeftOut {
			if o.Out != nil {
				fmt.Fprintf(o.Out, "combined check: %s left out: %s\n", l.Task, l.Reason)
			}
		}
		return res, nil
	}
	// The check holds no claims while its probes' gates are queued or run: each probe claims
	// its branches to act on its result, and releases them when it ends. A branch busy now is
	// left out.
	claimer := o.Claimer
	if claimer.Owner == "" {
		claimer = store.NewClaimer("keep")
	}
	free, err := leaveOutBusy(ctx, o, claimer, ready)
	if err != nil {
		return res, err
	}
	for _, l := range res.LeftOut {
		if o.Out != nil {
			fmt.Fprintf(o.Out, "combined check: %s left out: %s\n", l.Task, l.Reason)
		}
	}
	ready = slices.DeleteFunc(ready, func(r readyBranch) bool { return !slices.Contains(free, r.task.ID) })
	res.Branches = []string{}
	for _, r := range ready {
		res.Branches = append(res.Branches, r.task.ID)
	}
	if len(ready) < 2 {
		return res, nil
	}
	res.Ran = true
	steps.set("combined check", "")

	upstream := o.Cfg.Remote + "/" + o.Cfg.BaseBranch
	base, err := gitx.RevParse(ctx, o.Paths.Root, "refs/remotes/"+upstream)
	if err != nil {
		return res, fmt.Errorf("combined check: remote %s has no branch %s: %w", o.Cfg.Remote, o.Cfg.BaseBranch, err)
	}
	fp := fingerprint(base, ready, res.LeftOut)
	if !o.Force {
		cached, ok, err := cachedCombined(ctx, o, fp)
		if err != nil {
			return res, err
		}
		if ok {
			cached.Branches = res.Branches
			cached.LeftOut = res.LeftOut
			verdict := "green"
			switch {
			case cached.Passed:
			case cached.Partner != "":
				verdict = "red: " + cached.Culprit + "/" + cached.Partner
			case cached.Verdict == "several":
				verdict = "red: " + cached.Culprit + " with several"
			default:
				verdict = "red: " + cached.Culprit + " alone"
			}
			if o.Out != nil {
				fmt.Fprintf(o.Out, "combined check: unchanged since the last check (%s)\n", verdict)
			}
			return cached, nil
		}
	}
	var logDir string
	var startedAt time.Time
	started := false // combined-started is recorded
	// A check that started and then stops or fails says so, so that no reader sees it running.
	// Registered first, it runs last: it also sees a failure to remove the worktree or to
	// record combined-checked.
	defer func() {
		if !started {
			return
		}
		reason := ""
		switch {
		case res.Deferred != "":
			reason = "stopped: " + res.Deferred
		case len(res.Stopped) > 0:
			reason = "stopped: " + strings.Join(res.Stopped, " ") + " merged during the check"
		case err != nil:
			reason = "failed: " + err.Error()
		default:
			return
		}
		if _, aerr := o.Store.AppendEvent(context.WithoutCancel(ctx), "combined-stopped", "", "", map[string]any{
			"log_dir": logDir, "reason": reason}); aerr != nil {
			err = errors.Join(err, fmt.Errorf("record the combined check's stop: %w", aerr))
		}
	}()
	defer func() {
		if err != nil || len(res.Stopped) > 0 || res.Deferred != "" {
			return
		}
		heads := map[string]string{}
		for _, r := range ready {
			heads[r.task.ID] = r.br.HeadSHA
		}
		result := "green"
		if !res.Passed {
			result = "red"
		}
		if _, aerr := o.Store.AppendEvent(ctx, "combined-checked", "", "", map[string]any{
			"fingerprint": fp, "base": base, "branches": res.Branches, "heads": heads, "result": result,
			"verdict": res.Verdict, "culprit": res.Culprit, "partner": res.Partner, "with": res.With, "failed": res.Failed,
			"probes": res.Probes, "log_dir": logDir, "started_at": startedAt}); aerr != nil {
			err = fmt.Errorf("record the combined check result: %w", aerr)
		}
	}()
	home := ""
	if o.Pipeline != nil {
		home = o.Pipeline.Home
	}
	if home == "" {
		if home, err = os.UserHomeDir(); err != nil {
			return res, fmt.Errorf("combined check: no home directory for the default worktree root; set worktree_root: %w", err)
		}
	}
	wtRoot := o.Cfg.Worktrees(o.Paths.Root, home)
	wt, err := integrate.Add(ctx, o.Paths.Root, wtRoot, "combined-", base, nil)
	if err != nil {
		return res, fmt.Errorf("combined check: %w", err)
	}
	defer func() {
		if cerr := wt.Remove(ctx); cerr != nil {
			err = errors.Join(err, fmt.Errorf("combined check: %w", cerr))
		}
	}()
	dir := wt.Dir()

	h := o.Host
	if h == nil {
		h = host.NewExec()
	}
	if logDir, err = filepath.Abs(filepath.Join(o.Paths.Runs, "combined", filepath.Base(dir))); err != nil {
		return res, fmt.Errorf("combined check: resolve the log directory: %w", err)
	}
	c := &combined{
		Options: o, wt: wt, dir: dir, base: base, host: h, res: &res, ready: ready, lastFetch: combinedNow(o),
		logDir: logDir, claimer: claimer,
		env: host.AllowEnv(os.Environ(), append(append([]string{}, host.DefaultEnvAllow...), o.Cfg.EnvAllow...)),
	}
	defer func() {
		if derr := c.dropRefs(ctx); derr != nil {
			err = errors.Join(err, derr)
		}
	}()
	c.logf("combined check: merging %d ready branches onto %s (%s)", len(ready), upstream, strx.Short(base))
	startedAt = combinedNow(o)
	goals := []string{}
	for _, r := range ready {
		if !slices.Contains(goals, r.task.GoalID) {
			goals = append(goals, r.task.GoalID)
		}
	}
	if _, err := o.Store.AppendEvent(ctx, "combined-started", "", "", map[string]any{
		"tasks": res.Branches, "goals": goals, "branch_count": len(ready), "base": base,
		"log_dir": logDir, "started_at": startedAt,
		// The process running the check: it holds no claim while a probe's gate is queued or runs,
		// so the dashboard judges this process to tell that the check still runs.
		"owner": claimer.Owner, "pid": claimer.PID, "command": claimer.Command, "executable": claimer.Executable}); err != nil {
		return res, fmt.Errorf("record the combined check's start: %w", err)
	}
	started = true

	deps, err := readyDeps(ctx, o, ready)
	if err != nil {
		return res, err
	}
	found, err := integrate.Bisect(ctx, len(ready), func(ctx context.Context, idx []int) (probeResult, bool, error) {
		branches := make([]readyBranch, len(idx))
		for i, j := range idx {
			branches[i] = ready[j]
		}
		p, err := c.step(ctx, branches)
		return p, p.red, err
	}, integrate.BisectOptions[probeResult]{
		Deps: deps,
		// step has run the base by the time the search asks for it: at the first red probe.
		Base: func(ctx context.Context) (probeResult, bool, error) {
			if err := c.runBase(ctx); err != nil {
				return probeResult{}, false, err
			}
			return c.baseRes, c.baseRes.red, nil
		},
		Failures: func(p probeResult) ([]string, bool) { return p.tests, p.known },
		Detail:   func(p probeResult) string { return p.tail },
	})
	if errors.Is(err, errCombinedHeld) {
		c.logf("combined check: stopped before the next probe: %s", res.Deferred)
		return res, nil
	}
	if errors.Is(err, errCombinedMoved) {
		return res, nil // the probe logged which branch moved
	}
	if errors.Is(err, errCombinedStopped) {
		c.logf("combined check: stopped, %s merged during the check; the next pass rechecks", strings.Join(res.Stopped, " "))
		return res, nil
	}
	if err != nil {
		return res, err
	}
	res.Verdict = found.Verdict.String()
	if found.Verdict == integrate.Green {
		res.Passed = true
		c.logf("combined check: verdict: green")
		return res, c.clearPairReasons(ctx, ready)
	}
	culprit := ready[found.Culprit]
	res.Culprit, res.Failed = culprit.task.ID, found.Result.failed
	for _, i := range found.With {
		res.With = append(res.With, ready[i].task.ID)
	}
	switch found.Verdict {
	case integrate.Alone:
		c.logf("combined check: verdict: %s is red on top of its dependencies with the base", culprit.task.ID)
		return res, nil
	case integrate.Pair:
		p := ready[found.With[0]]
		res.Partner = p.task.ID
		c.logf("combined check: verdict: %s is red together with %s", culprit.task.ID, p.task.ID)
		return res, c.recordPair(ctx, culprit.task, p.task, found.Result.failed)
	case integrate.Several:
		c.logf("combined check: verdict: %s is red only together with several of %s, never with one alone",
			culprit.task.ID, strings.Join(res.With, ", "))
		return res, nil
	}
	return res, fmt.Errorf("combined check: the search returned an unknown verdict %s; this is a bug in mill", found.Verdict)
}

// readyDeps returns, for each ready branch, the indices of the earlier ready branches its
// task depends on, directly or through other tasks. A dependency later in the merge order is
// left out: the merge order cannot stack on it.
func readyDeps(ctx context.Context, o Options, ready []readyBranch) ([][]int, error) {
	pos := map[string]int{}
	for i, r := range ready {
		pos[r.task.ID] = i
	}
	deps := make([][]int, len(ready))
	for i, r := range ready {
		seen := map[string]bool{}
		queue := []string{r.task.ID}
		for len(queue) > 0 {
			id := queue[0]
			queue = queue[1:]
			ds, err := o.Store.TaskDeps(ctx, id)
			if err != nil {
				return nil, fmt.Errorf("combined check: read the dependencies of %s: %w", id, err)
			}
			for _, d := range ds {
				if seen[d] {
					continue
				}
				seen[d] = true
				queue = append(queue, d)
				if j, ok := pos[d]; ok && j < i {
					deps[i] = append(deps[i], j)
				}
			}
		}
		slices.Sort(deps[i])
	}
	return deps, nil
}

// step runs one probe of branches for the search and logs and records it. At the first red
// probe it runs the base first, so that the probe's line can say whether the base explains
// it. The base is probed at most once per check.
func (c *combined) step(ctx context.Context, branches []readyBranch) (probeResult, error) {
	if c.held(c.res) {
		return probeResult{}, errCombinedHeld
	}
	if err := c.stopIfMerged(ctx); err != nil {
		return probeResult{}, err
	}
	p, err := c.probe(ctx, branches)
	if err != nil {
		return p, err
	}
	n := c.n
	note := ""
	switch {
	case p.rerunGreen:
		note = noteRerunGreen
	case p.red:
		if err := c.runBase(ctx); err != nil {
			if errors.Is(err, errCombinedStopped) || errors.Is(err, errCombinedMoved) || errors.Is(err, errCombinedHeld) {
				c.record(n, branchIDs(branches), true, "")
			}
			return p, err
		}
		if c.onBase(p) {
			note = noteOnBase
		}
	}
	c.record(n, branchIDs(branches), p.red || p.rerunGreen, note)
	return p, nil
}

// runBase probes the base with no branches, once; later calls return its first error.
func (c *combined) runBase(ctx context.Context) error {
	if c.baseRan {
		return c.baseErr
	}
	if c.held(c.res) {
		return errCombinedHeld
	}
	if err := c.stopIfMerged(ctx); err != nil {
		return err
	}
	c.baseRan = true
	p, err := c.probe(ctx, nil)
	if err != nil {
		c.baseErr = err
		return err
	}
	c.baseRes = p
	if p.red && p.known {
		c.baseFails = p.tests
	}
	note := ""
	if p.rerunGreen {
		note = noteRerunGreen
	}
	c.record(c.n, []string{}, p.red || p.rerunGreen, note)
	return nil
}

// stopIfMerged runs before every probe after the first: it returns errCombinedStopped, with
// res.Stopped set, when mergedReady finds a ready branch merged into the base meanwhile. While
// a probe's gate runs, watchMerges makes the same check. The merged tasks are not landed here:
// the next sync lands them. A failed fetch is an error.
func (c *combined) stopIfMerged(ctx context.Context) error {
	if c.n == 0 {
		return nil
	}
	merged, err := c.mergedReady(ctx)
	if err != nil {
		return err
	}
	if len(merged) == 0 {
		return nil
	}
	c.res.Stopped = merged
	return errCombinedStopped
}

// mergedReady fetches the remote, at most once per MergeRecheckInterval, and returns the ready
// tasks, in merge order, that merged into the base. It returns none when the interval has not
// passed since the last fetch. A failed fetch or merge check is an error.
func (c *combined) mergedReady(ctx context.Context) ([]string, error) {
	interval := c.MergeRecheckInterval
	if interval == 0 {
		interval = DefaultMergeRecheckInterval
	}
	if _, held := c.heldNow(); held {
		return nil, nil // no fetch while held; the next probe's hold check stops the check
	}
	now := combinedNow(c.Options)
	c.mu.Lock()
	recent := interval > 0 && !c.lastFetch.IsZero() && now.Sub(c.lastFetch) < interval
	c.mu.Unlock()
	if recent {
		return nil, nil
	}
	if err := gitx.FetchRetry(ctx, c.Fetch, c.Sleep, c.Paths.Root, c.Cfg.Remote); err != nil {
		return nil, fmt.Errorf("combined check: checking whether a ready branch merged during the check: %w", err)
	}
	c.mu.Lock()
	c.lastFetch = now
	c.mu.Unlock()
	so := syncer.Options{Store: c.Store, Cfg: c.Cfg, Paths: c.Paths, Host: c.Host, Now: c.Now}
	var merged []string
	for _, r := range c.ready {
		method, err := syncer.Merged(ctx, so, r.task.ID)
		if err != nil {
			return nil, fmt.Errorf("combined check: check whether %s merged during the check: %w", r.task.ID, err)
		}
		if method != "" {
			merged = append(merged, r.task.ID)
		}
	}
	return merged, nil
}

// heldNow asks Hold without recording; the merge watcher calls it from its own goroutine.
func (c *combined) heldNow() (string, bool) {
	if c.Hold == nil {
		return "", false
	}
	return c.Hold()
}

// minMergeWatchInterval is how often, at most, a probe's watcher checks when
// MergeRecheckInterval is negative, so that it never busy-loops; maxMergeWatchInterval is how
// often, at least, it reads the ready branches from the store, however rarely it fetches.
const (
	minMergeWatchInterval = 10 * time.Millisecond
	maxMergeWatchInterval = 2 * time.Second
)

// mergeWatch is the outcome of a probe's watcher: why a ready branch counts as moved
// (branchMoved), the ready tasks that merged during the probe, or the error of a failed check.
type mergeWatch struct {
	moved  string
	merged []string
	err    error
}

// found reports whether the watcher ended the gate.
func (w mergeWatch) found() bool {
	return w.moved != "" || len(w.merged) > 0 || w.err != nil
}

// reason is why the gate the watcher ended was stopped, as the outcome of its command.
func (w mergeWatch) reason() string {
	switch {
	case w.err != nil:
		return "the combined check failed while its probe was queued or ran"
	case w.moved != "":
		return "the combined check stopped: " + w.moved
	}
	return "the combined check stopped: a ready branch merged during the check"
}

// watchMerges checks on every tick, while a probe's gate is queued or runs, whether a ready
// branch moved (branchMoved, read from the store) and then whether one merged (mergedReady,
// which fetches at most once per MergeRecheckInterval). When one did, or a check failed, it
// calls cancel, which ends the gate, and ends. It ticks every MergeRecheckInterval, and at least
// every maxMergeWatchInterval. The returned stop ends the watcher, waits for it and returns its
// outcome, which is empty when nothing moved or merged and no check failed.
//
// stop does not cancel a check in progress: it waits for it. A fetch killed by a signal can
// leave a ref's .lock file behind, which makes every later fetch of the repository fail. Only
// ctx, the probe's context, cancels a running check.
func (c *combined) watchMerges(ctx context.Context, cancel context.CancelFunc) (stop func() mergeWatch) {
	interval := c.MergeRecheckInterval
	switch {
	case interval == 0:
		interval = DefaultMergeRecheckInterval
	case interval < minMergeWatchInterval:
		interval = minMergeWatchInterval
	}
	interval = min(interval, maxMergeWatchInterval)
	quit := make(chan struct{})
	var w mergeWatch
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-quit:
				return
			case <-t.C:
			}
			var found mergeWatch
			found.moved, found.err = c.movedReady(ctx)
			if !found.found() {
				found.merged, found.err = c.mergedReady(ctx)
			}
			if found.err != nil && ctx.Err() != nil {
				return // the check was interrupted while it ran
			}
			if found.found() {
				w = found
				cancel()
				return
			}
		}
	}()
	return func() mergeWatch {
		close(quit)
		<-done
		return w
	}
}

// movedReady returns why the first ready branch, in merge order, that moved since the check
// began counts as moved (branchMoved); "" when none did.
func (c *combined) movedReady(ctx context.Context) (string, error) {
	for _, r := range c.ready {
		if reason, err := c.branchMoved(ctx, r); err != nil || reason != "" {
			return reason, err
		}
	}
	return "", nil
}

// branchMoved reads r's branch again and returns why it is not the one the check began with: it
// is gone, or its head or base changed. It returns "" when it is the same.
func (c *combined) branchMoved(ctx context.Context, r readyBranch) (string, error) {
	br, err := c.Store.GetBranch(ctx, r.task.ID)
	if errors.Is(err, store.ErrNotFound) {
		return fmt.Sprintf("%s lost its branch during its probe", r.task.ID), nil
	}
	if err != nil {
		return "", fmt.Errorf("combined check: read the branch of %s again: %w", r.task.ID, err)
	}
	if br.HeadSHA != r.br.HeadSHA || br.Base != r.br.Base || br.BaseSHA != r.br.BaseSHA {
		return fmt.Sprintf("%s moved during its probe", r.task.ID), nil
	}
	return "", nil
}

// combinedNow is the check's clock: o.Now, or time.Now.
func combinedNow(o Options) time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// onBase reports whether p is red with known failing tests that all fail on the base too.
func (c *combined) onBase(p probeResult) bool {
	if !p.red || !p.known || len(p.tests) == 0 || len(c.baseFails) == 0 {
		return false
	}
	for _, t := range p.tests {
		if !slices.Contains(c.baseFails, t) {
			return false
		}
	}
	return true
}

// record logs probe n's line and adds its summary to the result, in probe order.
func (c *combined) record(n int, ids []string, red bool, note string) {
	s := ProbeSummary{Branches: ids, Result: "green", Note: note}
	if red {
		s.Result = "red"
	}
	line := fmt.Sprintf("combined check: probe %d %s: %s", n, ProbeLabel(ids), s.Result)
	if note != "" {
		line += " (" + note + ")"
	}
	c.logf("%s", line)
	for len(c.res.Probes) < n {
		c.res.Probes = append(c.res.Probes, ProbeSummary{})
	}
	c.res.Probes[n-1] = s
}

// ProbeLabel is how reports name a probe's merged tasks: "[a b]", or "[base]" for the base
// with no branches.
func ProbeLabel(ids []string) string {
	if len(ids) == 0 {
		return "[base]"
	}
	return "[" + strings.Join(ids, " ") + "]"
}

func branchIDs(branches []readyBranch) []string {
	ids := make([]string, 0, len(branches))
	for _, b := range branches {
		ids = append(ids, b.task.ID)
	}
	return ids
}

// claimProbe claims the task of each of branches for c.claimer, once the probe's gate ended,
// and records "<role>: combined check" (the claimer's role, or its command when it has
// no role) as what it is doing with it. It then reads each branch again: one that is busy, or
// whose head or base changed since the check began, ends the check with errCombinedMoved and
// res.Deferred set, and is logged. c.claimed lists the tasks claimed, also when err is set.
func (c *combined) claimProbe(ctx context.Context, branches []readyBranch) error {
	for _, r := range branches {
		id := r.task.ID
		err := c.Store.ClaimTasks(ctx, c.claimer, []string{id})
		var busy *store.BusyError
		if errors.As(err, &busy) {
			return c.moved(fmt.Sprintf("%s is busy (%s) during its probe", id, busy.Doing))
		}
		if err != nil {
			return fmt.Errorf("combined check: %w", err)
		}
		c.claimed = append(c.claimed, id)
		if err := c.Store.SetClaimActivity(ctx, c.claimer, id, combinedActivity(c.claimer)); err != nil {
			return fmt.Errorf("combined check: %s: record step %q on its claim: %w", id, "combined check", err)
		}
	}
	for _, r := range branches {
		reason, err := c.branchMoved(ctx, r)
		if err != nil {
			return err
		}
		if reason != "" {
			return c.moved(reason)
		}
	}
	return nil
}

// moved ends the check for reason: it sets res.Deferred, logs it and returns errCombinedMoved.
// No result is recorded for the heads the check began with.
func (c *combined) moved(reason string) error {
	c.res.Deferred = reason
	c.logf("combined check: %s; checked again next pass", reason)
	return errCombinedMoved
}

// leaveOutBusy returns the ready tasks that are not busy, and logs each busy one as left out.
// It tells them apart by claiming each task for c and releasing it at once: the check holds
// no claim until a probe's gate ends.
func leaveOutBusy(ctx context.Context, o Options, c store.Claimer, ready []readyBranch) (free []string, err error) {
	for _, r := range ready {
		id := r.task.ID
		err := o.Store.ClaimTasks(ctx, c, []string{id})
		var busy *store.BusyError
		if errors.As(err, &busy) {
			if o.Out != nil {
				fmt.Fprintf(o.Out, "combined check: %s is busy (%s); left out\n", id, busy.Doing)
			}
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("combined check: %w", err)
		}
		if err := o.Store.ReleaseClaims(context.WithoutCancel(ctx), c, []string{id}); err != nil {
			return nil, fmt.Errorf("combined check: %w", err)
		}
		free = append(free, id)
	}
	return free, nil
}

// releaseProbe releases the claims the current probe took, also when its context is done.
func (c *combined) releaseProbe(ctx context.Context) error {
	if len(c.claimed) == 0 {
		return nil
	}
	err := c.Store.ReleaseClaims(context.WithoutCancel(ctx), c.claimer, c.claimed)
	c.claimed = nil
	if err != nil {
		return fmt.Errorf("combined check: %w", err)
	}
	return nil
}

// combinedActivity is c's claim activity during a combined check: "<role>: combined check",
// or its command when it has no role.
func combinedActivity(c store.Claimer) string {
	label := c.Role
	if label == "" {
		label = c.Command
	}
	return label + ": combined check"
}

// fingerprint identifies what a combined check covers: the base tip, the ready branch heads and
// the branches left out.
func fingerprint(base string, ready []readyBranch, leftOut []LeftOutBranch) string {
	parts := make([]string, 0, len(ready))
	for _, r := range ready {
		parts = append(parts, r.task.ID+"@"+r.br.HeadSHA)
	}
	sort.Strings(parts)
	fp := base + " " + strings.Join(parts, " ")
	if len(leftOut) > 0 {
		ids := make([]string, 0, len(leftOut))
		for _, l := range leftOut {
			ids = append(ids, l.Task)
		}
		sort.Strings(ids)
		fp += " left-out: " + strings.Join(ids, " ")
	}
	return fp
}

// leaveOutUnmoved removes from ready the branches whose parent task landed while the branch is
// not yet moved onto the base tip, and returns them with the reason; it logs each. A branch is
// moved when its recorded base is the base branch, not a landed parent's head, and the base tip contains its BaseSHA. A
// branch whose parents have not landed is kept. A check that cannot decide is an error.
func leaveOutUnmoved(ctx context.Context, o Options, ready []readyBranch) ([]readyBranch, []LeftOutBranch, error) {
	var kept []readyBranch
	var left []LeftOutBranch
	tip := ""
	for _, r := range ready {
		deps, err := o.Store.TaskDeps(ctx, r.task.ID)
		if err != nil {
			return nil, nil, fmt.Errorf("combined check: read the dependencies of %s: %w", r.task.ID, err)
		}
		landed := false
		parentHeads := map[string]bool{} // heads of the landed parents' branches
		for _, d := range deps {
			dt, err := o.Store.GetTask(ctx, d)
			if err != nil {
				return nil, nil, fmt.Errorf("combined check: read parent %s of %s: %w", d, r.task.ID, err)
			}
			if dt.Status != store.TaskLanded {
				continue
			}
			landed = true
			pb, err := o.Store.GetBranch(ctx, d)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, nil, fmt.Errorf("combined check: read the branch of parent %s of %s: %w", d, r.task.ID, err)
			}
			parentHeads[pb.HeadSHA] = true
		}
		if !landed {
			kept = append(kept, r)
			continue
		}
		if tip == "" {
			upstream := o.Cfg.Remote + "/" + o.Cfg.BaseBranch
			if tip, err = gitx.RevParse(ctx, o.Paths.Root, "refs/remotes/"+upstream); err != nil {
				return nil, nil, fmt.Errorf("combined check: remote %s has no branch %s: %w", o.Cfg.Remote, o.Cfg.BaseBranch, err)
			}
		}
		moved := r.br.Base == o.Cfg.BaseBranch && r.br.BaseSHA != "" && !parentHeads[r.br.BaseSHA]
		if moved {
			if moved, err = gitx.IsAncestor(ctx, o.Paths.Root, r.br.BaseSHA, tip); err != nil {
				return nil, nil, fmt.Errorf("combined check: decide whether %s was moved onto %s: %w", r.task.ID, o.Cfg.BaseBranch, err)
			}
		}
		if moved {
			kept = append(kept, r)
			continue
		}
		l := LeftOutBranch{Task: r.task.ID, Reason: "its parent landed; waiting to be moved onto " + o.Cfg.BaseBranch}
		left = append(left, l)
		if o.Out != nil {
			fmt.Fprintf(o.Out, "combined check: %s left out: %s\n", l.Task, l.Reason)
		}
	}
	return kept, left, nil
}

// cachedCombined returns the result of the latest combined check when it covered fp.
func cachedCombined(ctx context.Context, o Options, fp string) (CombinedResult, bool, error) {
	ev, ok, err := o.Store.LatestEvent(ctx, "combined-checked")
	if err != nil || !ok {
		return CombinedResult{}, false, err
	}
	var d struct {
		Fingerprint string         `json:"fingerprint"`
		Result      string         `json:"result"`
		Culprit     string         `json:"culprit"`
		Partner     string         `json:"partner"`
		Failed      string         `json:"failed"`
		Verdict     string         `json:"verdict"`
		With        []string       `json:"with"`
		Probes      []ProbeSummary `json:"probes"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		return CombinedResult{}, false, fmt.Errorf("combined-checked event %d is unreadable: %w", ev.Seq, err)
	}
	if d.Fingerprint != fp {
		return CombinedResult{}, false, nil
	}
	if d.Verdict == "" && d.Result == "green" {
		d.Verdict = "green" // recorded before verdicts were
	} else if d.Verdict == "" && d.Partner != "" {
		d.Verdict = "pair"
	}
	return CombinedResult{Ran: true, Passed: d.Result == "green", Verdict: d.Verdict, Culprit: d.Culprit,
		Partner: d.Partner, With: d.With, Failed: d.Failed, Probes: d.Probes, Cached: true}, true, nil
}

func (c *combined) logf(format string, a ...any) {
	if c.Out != nil {
		fmt.Fprintf(c.Out, format+"\n", a...)
	}
}

// probe rebuilds the throwaway worktree as the base tip with branches merged in order, keeps
// the merge alive with refs/mill/combined/<n> and runs check_cmd plus each merged task's checks
// on it as a repository gate command: queued with QueueWork, run at once otherwise. The check
// holds no claim while the gate is queued or runs; it claims the branches again to act on the
// result. A merge conflict is red. An error means the state could not be built or the gate
// could not run.
func (c *combined) probe(ctx context.Context, branches []readyBranch) (p probeResult, err error) {
	if err := c.wt.Reset(ctx, c.base, integrate.CleanNested); err != nil {
		return probeResult{}, fmt.Errorf("combined check: %w", err)
	}
	c.n++
	if _, err := c.Store.AppendEvent(ctx, "combined-probe", "", "", map[string]any{
		"probe": c.n, "branch_count": len(branches), "started_at": combinedNow(c.Options), "log_dir": c.logDir}); err != nil {
		return probeResult{}, fmt.Errorf("record the start of combined check probe %d: %w", c.n, err)
	}
	ids := branchIDs(branches)
	merges := make([]integrate.Branch, 0, len(branches))
	var checks []string
	for _, b := range branches {
		merges = append(merges, combinedMerge(b))
		checks = append(checks, b.task.Checks...)
	}
	conflict, err := c.wt.MergeAll(ctx, merges)
	if err != nil {
		return probeResult{}, fmt.Errorf("combined check: merge into the throwaway worktree: %w", err)
	}
	var g gate.Result
	if conflict == nil {
		commit, err := c.keep(ctx)
		if err != nil {
			return probeResult{}, err
		}
		in := gatecmd.Input{
			Commit: commit, Root: c.Paths.Root,
			Cmds:        strx.NonEmpty(append([]string{c.Cfg.CheckCmd}, checks...)),
			Fingerprint: store.GateFingerprint(c.Cfg.CheckCmd, checks, c.Cfg.GateEnv, c.Cfg.TestReports),
			Label:       gatecmd.CombinedLabel,
			LogDir:      filepath.Join(c.logDir, fmt.Sprintf("probe-%d", c.n)),
			Branches:    ids,
		}
		if g, err = c.gate(ctx, in); err != nil {
			return probeResult{}, err
		}
	}
	// The claims are taken to act on the result, and released when the probe ends.
	defer func() {
		if rerr := c.releaseProbe(ctx); rerr != nil {
			err = errors.Join(err, rerr)
		}
	}()
	if conflict == nil {
		if err := cannotRun(ids, g); err != nil {
			return probeResult{}, err
		}
	}
	if err := c.claimProbe(ctx, branches); err != nil {
		return probeResult{}, err
	}
	if conflict != nil {
		b := branches[conflict.Index]
		failed := fmt.Sprintf("  merge conflict: %s (%s) conflicts in %s", b.task.ID, b.br.Name, strings.Join(conflict.Files, ", "))
		return probeResult{red: true, failed: failed}, nil
	}
	return c.decide(ctx, ids, g)
}

// combinedRef is the ref that keeps the merge of probe n alive while the check runs.
func combinedRef(n int) string {
	return fmt.Sprintf("refs/mill/combined/%d", n)
}

// keep returns the merge commit of the current probe and points combinedRef(c.n) at it, so
// that it outlives the throwaway worktree's next reset until the check ends (dropRefs).
func (c *combined) keep(ctx context.Context) (string, error) {
	commit, err := gitx.RevParse(ctx, c.dir, "HEAD")
	if err != nil {
		return "", fmt.Errorf("combined check: read the merge of probe %d: %w", c.n, err)
	}
	ref := combinedRef(c.n)
	if _, err := gitx.Run(ctx, c.Paths.Root, "update-ref", ref, commit); err != nil {
		return "", fmt.Errorf("combined check: keep the merge of probe %d as %s: %w; check that the repository is writable", c.n, ref, err)
	}
	c.refs = append(c.refs, ref)
	return commit, nil
}

// dropRefs deletes the refs that kept the check's merges, also when ctx is done.
func (c *combined) dropRefs(ctx context.Context) error {
	var errs []error
	for _, ref := range c.refs {
		if _, err := gitx.Run(context.WithoutCancel(ctx), c.Paths.Root, "update-ref", "-d", ref); err != nil {
			errs = append(errs, fmt.Errorf("combined check: delete %s: %w; delete it with git update-ref -d %s", ref, err, ref))
		}
	}
	c.refs = nil
	return errors.Join(errs...)
}

// gate runs the gate of in, the current probe's merge, and returns its result, the first run's
// failing commands kept. With QueueWork it queues a gate command (priority 1) and waits for it,
// otherwise it runs it at once through gatecmd.RunSpec. While it waits or runs, a ready branch
// that merges stops the check with errCombinedStopped and one that moves with errCombinedMoved.
// However the check stops, its command is then ended skipped (abandon), queued or running.
func (c *combined) gate(ctx context.Context, in gatecmd.Input) (gate.Result, error) {
	gctx, gcancel := context.WithCancel(ctx)
	defer gcancel()
	stop := c.watchMerges(gctx, gcancel)
	var g gate.Result
	var id int64
	var err error
	if c.QueueWork {
		id, err = gatecmd.Queue(ctx, c.Store, in, combinedGatePriority, "combined check probe "+strconv.Itoa(c.n), combinedNow(c.Options))
		if err != nil {
			stop()
			return gate.Result{}, fmt.Errorf("combined check: %w", err)
		}
		c.logf("combined check: probe %d queued as gate command %d", c.n, id)
		g, err = c.await(gctx, id)
	} else {
		in.Dir = c.dir
		var out gatecmd.SpecOutcome
		runs := 0
		out, err = gatecmd.RunSpec(gctx, c.gateDeps(), in, gatecmd.Hooks{
			Prefix: "combined check", Rerun: true, Slot: c.inlineSlot(),
			Leftovers: combinedLeftovers{c},
			Record: func(ctx context.Context, g gate.Result) error {
				c.notes(g)
				if runs++; runs == 1 && ctx.Err() == nil && integrate.CannotRun(g) == nil && !g.Passed {
					c.logf("combined check: probe %d: re-running %d failing command(s) once", c.n, len(firstRun(g).Commands))
				}
				return nil
			},
			OnAcquired: func() error {
				c.steps.set("combined check", "")
				return nil
			},
		})
		g = out.Result
	}
	w := stop()
	if ctx.Err() == nil && w.found() {
		if aerr := c.abandon(ctx, id, w.reason()); aerr != nil {
			return gate.Result{}, errors.Join(w.err, aerr)
		}
		if w.err != nil {
			return gate.Result{}, w.err
		}
		if w.moved != "" {
			return gate.Result{}, c.moved(w.moved)
		}
		c.res.Stopped = w.merged
		return gate.Result{}, errCombinedStopped
	}
	if ctx.Err() != nil {
		aerr := c.abandon(ctx, id, "the combined check was interrupted")
		return gate.Result{}, errors.Join(fmt.Errorf("combined check interrupted: %w", ctx.Err()), aerr)
	}
	if err != nil {
		aerr := c.abandon(ctx, id, "the combined check failed while it waited for the gate")
		return gate.Result{}, errors.Join(fmt.Errorf("combined check: %w", err), aerr)
	}
	return g, nil
}

// combinedGatePriority is the priority of a probe's gate command: it gets a freed gate slot
// before the task gates of the pipeline.
const combinedGatePriority = 1

// await waits for the probe's gate command id to end and returns its result.
func (c *combined) await(ctx context.Context, id int64) (gate.Result, error) {
	if _, err := gatecmd.Await(ctx, c.Store, id, c.GateSlotPoll, nil); err != nil {
		return gate.Result{}, err
	}
	g, status, reason, err := gatecmd.Result(ctx, c.Store, id)
	if err != nil {
		return gate.Result{}, err
	}
	if status == store.CommandSkipped {
		return gate.Result{}, fmt.Errorf("gate command %d of probe %d was skipped: %s; the next pass checks again", id, c.n, reason)
	}
	return g, nil
}

// abandon ends the probe's gate command id skipped for reason, also when ctx is done: a queued
// one never runs, and the executor of a running one stops its processes. Id 0 (none queued) and
// a command that has ended are left alone. So is one the probe only joined, as its tree was
// being gated already (gatecmd.Queue): it gates a task, which still needs its result.
func (c *combined) abandon(ctx context.Context, id int64, reason string) error {
	if id == 0 {
		return nil
	}
	ctx = context.WithoutCancel(ctx)
	cmd, err := c.Store.CommandByID(ctx, id)
	if err != nil {
		return fmt.Errorf("combined check: stop gate command %d of probe %d: %w", id, c.n, err)
	}
	if _, probe := gatecmd.CombinedProbe(cmd); !probe {
		c.logf("combined check: probe %d: gate command %d is not the check's own; left alone", c.n, id)
		return nil
	}
	ok, err := c.Store.StopCommand(ctx, id, reason, combinedNow(c.Options))
	if err != nil {
		return fmt.Errorf("combined check: %w", err)
	}
	if ok {
		did := "skipped"
		if cmd.State == store.CommandRunning {
			did = "stopped"
		}
		c.logf("combined check: probe %d: gate command %d %s: %s", c.n, id, did, reason)
	}
	return nil
}

// inlineSlot is the gate slot (max_parallel_gates) a probe run at once (QueueWork false) takes,
// as an inline task gate does; a queued probe's executor holds its own.
func (c *combined) inlineSlot() *gate.Slot {
	h := store.GateHolder{TaskID: combinedGateHolder, Attempt: c.n, PID: os.Getpid(), Priority: combinedGatePriority}
	onWait := func() {
		c.steps.set("combined check", "gate slot")
		c.logf("combined check: probe %d waits for a free gate slot", c.n)
	}
	if c.Pipeline != nil {
		return c.Pipeline.GateSlot(h, onWait)
	}
	return &gate.Slot{Store: c.Store, Holder: h, Max: max(c.Cfg.MaxParallelGates, 1), Poll: pipeline.DefaultGateSlotPoll, OnWait: onWait}
}

// combinedGateHolder is the gate slot holder name of a combined check probe run at once.
const combinedGateHolder = "combined check"

// gateDeps are the gate command dependencies of a probe run at once (QueueWork false).
func (c *combined) gateDeps() gatecmd.Deps {
	probe := c.LoadProbe
	if probe == nil {
		probe = publish.LoadWaitSystem()
	}
	poll := c.LoadPoll
	if poll <= 0 {
		poll = pipeline.DefaultLoadPoll
	}
	var home string
	if c.Pipeline != nil {
		home = c.Pipeline.Home
	}
	return gatecmd.Deps{
		Store: c.Store, Config: c.liveCfg, Paths: c.Paths, Host: c.host, Now: c.Now, Log: c.Out,
		Home: home, Env: c.env, LoadProbe: c.steps.loadProbe("combined check", probe, c.liveCfg()), LoadPoll: poll,
	}
}

// decide reads the gate result g of the merge of ids: a failure counts only when it repeats,
// so a failure that passed on its re-run is recorded as flaky and is not red.
func (c *combined) decide(ctx context.Context, ids []string, g gate.Result) (probeResult, error) {
	rr := firstRun(g)
	if g.Passed && len(rr.Commands) == 0 {
		return probeResult{}, nil
	}
	failed := publish.FailedCommands(g)
	if g.Passed {
		if err := c.recordFlaky(ctx, ids, rr); err != nil {
			return probeResult{}, err
		}
		return probeResult{rerunGreen: true, failed: failed}, nil
	}
	tests, known := failingTests(g, rr)
	return probeResult{red: true, failed: failed, tests: tests, known: known, tail: firstFailingTail(g)}, nil
}

// cannotRun is the error of a gate result g of the merge of ids that is not a verdict on the
// code; nil when it is one.
func cannotRun(ids []string, g gate.Result) error {
	err := integrate.CannotRun(g)
	if err == nil && strings.HasPrefix(g.Reason, "the gate could not run") {
		err = errors.New(g.Reason)
	}
	if err != nil {
		return fmt.Errorf("combined check: the gate could not run on %s: %w", ProbeLabel(ids), err)
	}
	return nil
}

// firstRun is what the re-run of g's failing commands covered: each command that failed on
// the first run, with the tests it named.
func firstRun(g gate.Result) integrate.Rerun {
	rr := integrate.Rerun{Tests: map[string][]string{}}
	for _, cr := range g.Commands {
		if cr.Passed() || cr.Skipped {
			continue
		}
		rr.Commands = append(rr.Commands, cr.Cmd)
		if tests, ok, err := gate.FailedTests(cr); err == nil && ok {
			rr.Tests[cr.Cmd] = tests
		}
	}
	return rr
}

// firstFailingTail returns the last combinedTailLines lines of the output of g's first failing
// command.
func firstFailingTail(g gate.Result) string {
	for _, cr := range g.Commands {
		if cr.Passed() {
			continue
		}
		lines := strings.Split(strings.TrimRight(cr.Tail, "\n"), "\n")
		if len(lines) > combinedTailLines {
			lines = lines[len(lines)-combinedTailLines:]
		}
		return strings.TrimRight(strings.Join(lines, "\n"), "\n")
	}
	return ""
}

// failingTests returns the failing tests of g, as "<command>: <test>": from each failing
// command's structured results, or else from the tests its re-run named. known is false when
// a failing command names no test.
func failingTests(g gate.Result, rr integrate.Rerun) (tests []string, known bool) {
	for _, cr := range g.Commands {
		if cr.Passed() {
			continue
		}
		names, ok, err := gate.FailedTests(cr)
		if err != nil || !ok {
			names = rr.Tests[cr.Cmd]
		}
		if len(names) == 0 {
			return nil, false
		}
		for _, t := range names {
			tests = append(tests, cr.Cmd+": "+t)
		}
	}
	return tests, len(tests) > 0
}

// liveCfg is the configuration the load wait reads: Options.Config, or Options.Cfg when nil.
func (o Options) liveCfg() config.Config {
	if o.Config != nil {
		return o.Config()
	}
	return o.Cfg
}

func (c *combined) notes(g gate.Result) {
	for _, cr := range g.Commands {
		if cr.Note != "" {
			c.logf("combined check: probe %d: %s: %s", c.n, cr.Cmd, cr.Note)
		}
	}
}

// leftovers logs and records the processes the gate's commands left running, which the gate
// killed. The event names the goal when the check runs for one goal and the task id
// "combined" otherwise. It is recorded also when the check is interrupted; a failure to
// record is a warning and leaves the probe's result alone.
func (c *combined) leftovers(ctx context.Context, g gate.Result) {
	taskID := ""
	if c.Goal == "" {
		taskID = "combined"
	}
	for _, cr := range g.Commands {
		if len(cr.Leftover) == 0 {
			continue
		}
		c.logf("combined check: probe %d: killed %d leftover process(es) started by the gate: %s", c.n, len(cr.Leftover), strings.Join(cr.Leftover, ", "))
		data := map[string]any{"role": "gate", "phase": "combined check", "probe": c.n, "cmd": cr.Cmd, "commands": cr.Leftover}
		if _, err := c.Store.AppendEvent(context.WithoutCancel(ctx), "leftover_killed", c.Goal, taskID, data); err != nil {
			c.logf("combined check: probe %d: warning: could not record the killed leftover processes: %v", c.n, err)
		}
	}
}

// combinedLeftovers records the leftover processes of a probe's runs for gate.Check. It
// never fails the check.
type combinedLeftovers struct{ c *combined }

func (r combinedLeftovers) RecordLeftovers(ctx context.Context, _ string, g gate.Result) error {
	r.c.leftovers(ctx, g)
	return nil
}

// recordFlaky appends a combined-flaky event naming the commands and tests that failed once
// and passed on the re-run, and reports them.
func (c *combined) recordFlaky(ctx context.Context, ids []string, r integrate.Rerun) error {
	data := map[string]any{"probe": c.n, "branches": ids, "base": c.base, "commands": r.Commands}
	if len(r.Tests) > 0 {
		data["tests"] = r.Tests
	}
	if _, err := c.Store.AppendEvent(ctx, "combined-flaky", "", "", data); err != nil {
		return fmt.Errorf("record the combined check's flaky failures: %w", err)
	}
	n, names := r.FlakyTests()
	c.logf("combined check: %d test(s) failed once and passed on re-run: %s", n, strings.Join(names, ", "))
	return nil
}

// pairReasonPrefix starts the reason recordPair writes; clearPairReasons finds it by it.
const pairReasonPrefix = "combined check: merged together with "

// clearPairReasons clears, on the ready tasks of a green combined check, the reason an
// earlier red check wrote with recordPair: the conflict it described is gone. Each task is
// read again so that a reason set meanwhile by someone else is kept.
func (c *combined) clearPairReasons(ctx context.Context, ready []readyBranch) error {
	for _, rb := range ready {
		t, err := c.Store.GetTask(ctx, rb.task.ID)
		if err != nil {
			return fmt.Errorf("combined check: read %s to clear its combined conflict reason: %w", rb.task.ID, err)
		}
		if !strings.HasPrefix(t.Reason, pairReasonPrefix) || (t.Status != store.TaskVerified && !store.IsPublished(t.Status)) {
			continue
		}
		if err := c.Store.SetTaskReason(ctx, t.ID, ""); err != nil {
			return fmt.Errorf("combined check: clear the combined conflict reason of %s after a green check: %w", t.ID, err)
		}
	}
	return nil
}

// recordPair appends a combined-conflict event naming both tasks and sets both reasons. The
// statuses are left alone; a later green check clears the reasons (clearPairReasons).
func (c *combined) recordPair(ctx context.Context, culprit, partner store.Task, failed string) error {
	goalID := ""
	if culprit.GoalID == partner.GoalID {
		goalID = culprit.GoalID
	}
	if _, err := c.Store.AppendEvent(ctx, "combined-conflict", goalID, culprit.ID, map[string]any{
		"tasks": []string{partner.ID, culprit.ID}, "culprit": culprit.ID, "partner": partner.ID,
		"base": c.base, "failed": failed}); err != nil {
		return fmt.Errorf("record the combined conflict of %s and %s: %w", culprit.ID, partner.ID, err)
	}
	for _, p := range [][2]string{{culprit.ID, partner.ID}, {partner.ID, culprit.ID}} {
		reason := fmt.Sprintf(pairReasonPrefix+"%s onto %s (%s) the gate fails:\n%s",
			p[1], c.Cfg.Remote+"/"+c.Cfg.BaseBranch, strx.Short(c.base), failed)
		if err := c.Store.SetTaskReason(ctx, p[0], reason); err != nil {
			return fmt.Errorf("record the combined conflict in the reason of %s: %w", p[0], err)
		}
	}
	return nil
}

// gatedAtHead reports whether the branch br of task t, in the repository at root, is gated at
// its head: its gate ran there, or t is ci-green or mergeable and its published commit has the
// tree of the head, as after a restack whose gate was deferred to CI (deferGateToCI). A tree
// that cannot be read is an error.
func gatedAtHead(ctx context.Context, root string, t store.Task, br store.Branch) (bool, error) {
	if br.Name == "" || br.HeadSHA == "" {
		return false, nil
	}
	if br.GateSHA == br.HeadSHA {
		return true, nil
	}
	if (t.Status != store.TaskCIGreen && t.Status != store.TaskMergeable) || br.PublishedSHA == "" {
		return false, nil
	}
	pubTree, err := gitx.TreeOf(ctx, root, br.PublishedSHA)
	if err != nil {
		return false, fmt.Errorf("read the tree of the published commit %s of %s: %w; run `git fetch` and try again", strx.Short(br.PublishedSHA), t.ID, err)
	}
	headTree, err := gitx.TreeOf(ctx, root, br.HeadSHA)
	if err != nil {
		return false, fmt.Errorf("read the tree of the head %s of %s: %w; check that its branch %s still exists", strx.Short(br.HeadSHA), t.ID, err, br.Name)
	}
	return pubTree == headTree, nil
}

// readyBranches lists the verified and published tasks gated at their head (gatedAtHead), ordered
// by goal and then by plan order. A non-empty o.Tasks leaves out every other task. A goal that
// landed, or whose tasks have all ended, is skipped. One whose plan cannot be read or ordered
// is an error when o names it or one of its tasks; otherwise its tasks are left out and it is
// reported, unless badGoals, the goals reported so far, has it.
func readyBranches(ctx context.Context, o Options, badGoals map[string]bool) ([]readyBranch, error) {
	var goals []store.Goal
	if o.Goal != "" {
		g, err := o.Store.GetGoal(ctx, o.Goal)
		if err != nil {
			return nil, fmt.Errorf("goal %s: %w", o.Goal, err)
		}
		goals = []store.Goal{g}
	} else {
		var err error
		if goals, err = o.Store.ListGoals(ctx); err != nil {
			return nil, err
		}
	}
	var out []readyBranch
	for _, g := range goals {
		tasks, err := o.Store.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		if g.Status == store.GoalLanded || !slices.ContainsFunc(tasks, func(t store.Task) bool {
			return t.Status != store.TaskLanded && t.Status != store.TaskDropped
		}) {
			continue
		}
		byID := map[string]store.Task{}
		for _, t := range tasks {
			byID[t.ID] = t
		}
		locals, err := keepGoingOrder(ctx, o.Store, g)
		if err != nil {
			// Tasks asked for by name must not be left out of the check unnoticed.
			if o.Goal != "" || slices.ContainsFunc(o.Tasks, func(id string) bool { _, ok := byID[id]; return ok }) {
				return nil, err
			}
			if !badGoals[g.ID] {
				badGoals[g.ID] = true
				keepGoingWarn(o, "combined check: %v; its tasks are left out", err)
			}
			continue
		}
		for _, l := range locals {
			t, ok := byID[store.TaskID(g.ID, l)]
			if !ok || (t.Status != store.TaskVerified && !store.IsPublished(t.Status)) {
				continue
			}
			if len(o.Tasks) > 0 && !slices.Contains(o.Tasks, t.ID) {
				continue
			}
			br, err := o.Store.GetBranch(ctx, t.ID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", t.ID, t.Status, err)
			}
			if ok, err := gatedAtHead(ctx, o.Paths.Root, t, br); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
			out = append(out, readyBranch{task: t, br: br})
		}
	}
	return out, nil
}

// keepGoingOrder returns the tasks of goal g's task graph in dependency order.
func keepGoingOrder(ctx context.Context, s *store.Store, g store.Goal) ([]string, error) {
	pl, err := s.GoalGraph(ctx, g.ID)
	if err != nil {
		return nil, fmt.Errorf("the task graph of goal %s could not be read: %w; check its tasks and dependencies with `mill goal show %s`", g.ID, err, g.ID)
	}
	locals, err := pl.Order()
	if err != nil {
		return nil, fmt.Errorf("the task graph of goal %s cannot be ordered: %w; fix its dependencies with `mill task edit`", g.ID, err)
	}
	return locals, nil
}

// keepGoingWarn writes a one-line problem to o.Stderr, or to o.Out when that is nil.
func keepGoingWarn(o Options, format string, a ...any) {
	w := o.Stderr
	if w == nil {
		w = o.Out
	}
	if w == nil {
		w = os.Stderr
	}
	fmt.Fprintf(w, format+"\n", a...)
}
