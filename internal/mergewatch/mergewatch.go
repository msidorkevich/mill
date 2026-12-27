// Package mergewatch notices reviews merged on the forge between syncs: a pass (Check) fetches
// the remote once, lands every published task whose review reached the base branch and any goal
// those landings finished, and Loop runs that pass on a timer. It also keeps the open notes PRs
// of the repository up to date (RefreshNotes).
//
// A pass lands: by itself it does no restacks, gates, CI polls or hook retries; `mill sync`
// does. A caller of Loop may add a step after each pass through Options.AfterCheck (`mill run`
// restacks and publishes the tasks in its scope there).
package mergewatch

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
)

// Options configure a merge check.
type Options struct {
	Store *store.Store
	Cfg   config.Config
	Paths project.Paths
	// Goal limits the check to the tasks of one goal; "" checks every goal.
	Goal string
	// Claimer claims each task before it is landed; the zero value means
	// store.NewClaimer("mergewatch"). The role is only the label its claim activities start with;
	// liveness follows this process's mill subcommand (e.g. "run" inside `mill run`).
	Claimer store.Claimer
	// Out gets the lines Loop prints; nil discards.
	Out io.Writer
	// Now is the clock the merge check and the notes PRs are recorded with; nil means time.Now.
	Now func() time.Time
	// AfterCheck, when set, is called by Loop after every Check, a failed one too, with what it
	// did, and before RefreshNotes. Loop waits for it to return.
	AfterCheck func(ctx context.Context, res Result)
	// CheckLock, when set, is held by Loop around each Check, so a caller that takes it knows no
	// check holds a task's claim meanwhile.
	CheckLock sync.Locker
}

// Landed is a task a check found merged and landed.
type Landed struct {
	TaskID string `json:"task_id"`
	Method string `json:"method"`
}

// Result is what one Check did.
type Result struct {
	Landed []Landed      `json:"landed"`
	Busy   []syncer.Busy `json:"busy"` // claimed elsewhere; left for the next check
	// GoalsLanded lists the goals this check landed, each once: the goals whose last unfinished
	// task it landed and any goal in scope it found with every task landed or dropped (left
	// unlanded by an earlier check that was interrupted, or by a crash).
	GoalsLanded []string `json:"goals_landed"`
}

func (o Options) now() time.Time {
	if o.Now != nil {
		return o.Now()
	}
	return time.Now()
}

// Check fetches the remote once and lands every task in scope with a recorded published commit
// (whatever its status, except landed or dropped) whose review reached the base branch, each
// under its claim, then each goal those landings finished, then every other goal in scope (o.Goal,
// or every goal) whose tasks have all landed or been dropped, at least one landed. A busy task
// (its claim held live, e.g. by a running fixer) is listed in Result.Busy and left unchanged.
//
// A cancel of ctx stops the task loop but not the goal landings, which run under a context the
// cancel does not reach, so no goal is left done after its last task landed. Check then returns
// the ctx error and does not record the check. When every task was checked without error, the
// time of the check is recorded.
func Check(ctx context.Context, o Options) (Result, error) {
	res := Result{Landed: []Landed{}, Busy: []syncer.Busy{}, GoalsLanded: []string{}}
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("mergewatch")
	}
	root, remote := o.Paths.Root, o.Cfg.Remote
	if remote == "" {
		return res, fmt.Errorf("no remote is set, so merges on the forge cannot be seen; set `remote` in %s", o.Paths.Config)
	}
	if err := gitx.Fetch(ctx, root, remote); err != nil {
		return res, fmt.Errorf("fetch %s: %w; make sure %s can be reached", remote, err, remote)
	}
	// Every task with a published commit, whatever its status: a review may merge while a
	// fixer runs on its task or while the task waits for recovery.
	ts, err := o.Store.PublishedCommitTasks(ctx, o.Goal)
	if err != nil {
		return res, err
	}
	so := syncer.Options{Store: o.Store, Cfg: o.Cfg, Paths: o.Paths, Claimer: o.Claimer, Now: o.Now}
	w := claimwork.Worker{Store: o.Store, Claimer: o.Claimer, OnBusy: func(id, doing string) {
		res.Busy = append(res.Busy, syncer.Busy{TaskID: id, Doing: doing})
	}}
	var errs []error
	var stopped error // the ctx error that stopped the task loop
	for _, t := range ts {
		id := t.ID
		if err := ctx.Err(); err != nil {
			stopped = err
			break
		}
		if t.Status == store.TaskRunning {
			// A running task cannot be claimed: one held live (a fixer running on it) is
			// reported busy; one no live process holds (left by a crash before recovery) is
			// landed if merged.
			landed, method, busy, err := syncer.LandIfMergedOrBusy(ctx, so, id)
			if landed {
				res.Landed = append(res.Landed, Landed{TaskID: id, Method: method})
			}
			res.Busy = append(res.Busy, busy...)
			if err != nil {
				errs = append(errs, fmt.Errorf("%s: %w", id, err))
			}
			continue
		}
		err := w.WithClaim(ctx, id, t.Status, func() error {
			// LandIfMerged claims the task again with the same claimer, which it already holds.
			landed, method, err := syncer.LandIfMerged(ctx, so, id)
			if landed {
				res.Landed = append(res.Landed, Landed{TaskID: id, Method: method})
			}
			return err
		})
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", id, err))
		}
	}
	// The goals land under a context a cancel cannot end: a cancel between landing a goal's last
	// task and landing the goal would otherwise leave the goal done.
	bg := context.WithoutCancel(ctx)
	var goals []string // of the landed tasks, each once
	for _, l := range res.Landed {
		t, err := o.Store.GetTask(bg, l.TaskID)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: find its goal: %w", l.TaskID, err))
			continue
		}
		if t.GoalID != "" && !slices.Contains(goals, t.GoalID) {
			goals = append(goals, t.GoalID)
		}
	}
	landGoal := func(goal string) {
		landed, err := syncer.LandGoalIfFinished(bg, o.Store, goal)
		if err != nil {
			errs = append(errs, fmt.Errorf("goal %s: %w", goal, err))
		}
		if landed {
			res.GoalsLanded = append(res.GoalsLanded, goal)
		}
	}
	for _, goal := range goals {
		landGoal(goal)
	}
	// Sweep the goals in scope: one an earlier check or a crash left done with every task
	// landed lands now.
	var scope []string
	if o.Goal != "" {
		g, err := o.Store.GetGoal(bg, o.Goal)
		if err != nil {
			errs = append(errs, fmt.Errorf("goal %s: %w", o.Goal, err))
		} else {
			scope = append(scope, g.ID)
		}
	} else {
		gs, err := o.Store.ListGoals(bg)
		if err != nil {
			errs = append(errs, fmt.Errorf("list the goals: %w", err))
		}
		for _, g := range gs {
			scope = append(scope, g.ID)
		}
	}
	for _, goal := range scope {
		if !slices.Contains(goals, goal) {
			goals = append(goals, goal)
			landGoal(goal)
		}
	}
	if stopped != nil {
		// Not every task was checked, so the check is not recorded.
		if len(errs) > 0 {
			return res, errors.Join(append([]error{stopped}, errs...)...)
		}
		return res, stopped
	}
	if len(errs) > 0 {
		return res, fmt.Errorf("merge check: %w; fix the cause and run `mill sync`", errors.Join(errs...))
	}
	if err := o.Store.RecordMergeCheck(ctx, root, o.now()); err != nil {
		return res, err
	}
	return res, nil
}

// RefreshNotes asks the status hook for the open PRs of the branches matching each of
// cfg.NeedsBranches and records them, merged by number, as the notes PRs of the repository.
// Without a status hook or patterns it does nothing.
func RefreshNotes(ctx context.Context, o Options) error {
	if !hook.ForgeQueries(o.Cfg) || len(o.Cfg.NeedsBranches) == 0 {
		return nil
	}
	r := hook.Runner{Store: o.Store, Cfg: o.Cfg, Root: o.Paths.Root, Now: o.Now}
	byNumber := map[int]store.NotesPR{}
	for _, pattern := range o.Cfg.NeedsBranches {
		prs, err := hook.ListPRs(ctx, r, pattern)
		if err != nil {
			return fmt.Errorf("refresh the notes PRs: %w", err)
		}
		for _, pr := range prs {
			byNumber[pr.Number] = store.NotesPR{Number: pr.Number, Branch: pr.Branch, URL: pr.URL, Title: pr.Title}
		}
	}
	prs := make([]store.NotesPR, 0, len(byNumber))
	for _, pr := range byNumber {
		prs = append(prs, pr)
	}
	sort.Slice(prs, func(i, j int) bool { return prs[i].Number < prs[j].Number })
	return o.Store.SetNotesPRs(ctx, o.Paths.Root, prs, o.now())
}

// Loop runs Check, then AfterCheck (when set), then RefreshNotes, at once and again each time wait returns true. wait gets
// interval and blocks until the next check is due; it returns false to stop the loop. Loop
// prints one line per landed task and per landed goal, and one line per failed Check or RefreshNotes, which does
// not stop it. It returns when ctx ends or wait returns false.
func Loop(ctx context.Context, o Options, interval time.Duration, wait func(ctx context.Context, d time.Duration) bool) {
	out := o.Out
	if out == nil {
		out = io.Discard
	}
	if wait == nil {
		wait = Wait
	}
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("mergewatch")
	}
	for {
		if o.CheckLock != nil {
			o.CheckLock.Lock()
		}
		res, err := Check(ctx, o)
		if o.CheckLock != nil {
			o.CheckLock.Unlock()
		}
		for _, l := range res.Landed {
			fmt.Fprintf(out, "%s: merged on the forge; landed\n", l.TaskID)
		}
		for _, g := range res.GoalsLanded {
			fmt.Fprintf(out, "%s: every task landed; goal landed\n", g)
		}
		if ctx.Err() != nil {
			return
		}
		if err != nil {
			fmt.Fprintf(out, "merge check failed: %s; checking again in %s\n", oneLine(err), interval)
		}
		if o.AfterCheck != nil {
			o.AfterCheck(ctx, res)
			if ctx.Err() != nil {
				return
			}
		}
		if err := RefreshNotes(ctx, o); err != nil && ctx.Err() == nil {
			fmt.Fprintf(out, "notes PRs not refreshed: %s; trying again in %s\n", oneLine(err), interval)
		}
		if ctx.Err() != nil || !wait(ctx, interval) {
			return
		}
	}
}

// oneLine is err's message with its line breaks (git prints several lines) folded into spaces.
func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}

// Wait waits for d to pass; it returns false when ctx ends first.
func Wait(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
