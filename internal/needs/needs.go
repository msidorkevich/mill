// Package needs lists the items that wait for an operator decision ("Needs you"): draft plans
// to approve, sent-back, blocked or failed tasks to retry or drop, running tasks no run works
// on (stuck), approved goals with pending work and no live `mill run` to start, verified tasks
// to approve (only with manual publishing; with auto-publish a verified task is queued or
// being published), the out-of-scope findings of verified, not yet approved tasks whose owners
// have not landed, goals with published tasks that no live, healthy keeper watch covers, goals
// with open PRs whose merges were not checked recently, published PRs
// to review and merge on the forge in stack order (or, when a task's publish hook failed, the
// hook to re-run because no PR was opened), and open notes PRs to merge. It only reads the
// store; the caller reports which goals a live `mill run` works on, which tasks a live run
// claims, which tasks are being moved, when merges were last checked, the keeper
// watches, the forge and the open notes PRs. Informational items (Item.Info) say what mill is
// already handling: a task being moved, a task waiting to restack, and pending tasks a running
// `mill run` covers.
//
// With a CI status hook (Options.CIHook), a published task is listed only once a CI status is
// recorded for it. A published PR is listed for merging only when MergeWait finds it safe: green
// CI at its published head, not a draft, mergeable on the forge and every dependency landed;
// otherwise its merge item is informational and says what it waits for.
package needs

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/blockclear"
	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/waves"
)

// Item kinds, in the order Compute lists them within a goal.
const (
	KindApprovePlan = "approve-plan"
	KindDecide      = "decide"
	// KindStuck is a running task that no live run works on.
	KindStuck   = "stuck"
	KindRunGoal = "run-goal"
	// KindRunStopped stands in for the run-goal and uncovered items of a goal whose `mill run`
	// stopped (Options.DeadRun).
	KindRunStopped  = "run-stopped"
	KindApproveTask = "approve-task"
	// KindStaleMerges is a goal with open PRs whose merges were not checked recently.
	KindStaleMerges = "stale-merges"
	// KindNoWatch is a goal with published tasks that no keeper watch covers, or whose watch is
	// dead or failed its last pass.
	KindNoWatch = "no-watch"
	KindMerge   = "merge"
	// KindHookFailed stands in for the merge item of a published task whose publish hook
	// failed: no PR was opened, so there is nothing to review yet.
	KindHookFailed = "hook-failed"
	// KindNoCI is a published task whose push has had no CI run for longer than the CI start
	// grace; `mill task republish` pushes it again.
	KindNoCI = "no-ci"
	// KindPRComments is a published task with new PR comments the operator has not confirmed or
	// ignored yet.
	KindPRComments = "pr-comments"
	// KindNotesPR is an open notes PR; notes PR items follow the goal items.
	KindNotesPR = "notes-pr"
	// KindOutOfScope is one verifier finding about a file another task owns, left to that task
	// when the verified, not yet approved task passed; one item per finding.
	KindOutOfScope = "out-of-scope"
	// KindMoving is an informational item: a task being moved, in place of its decide, stuck,
	// approve-task and merge items.
	KindMoving = "moving"
	// KindRunCovers is an informational item: a goal with pending tasks that a running `mill run`
	// covers.
	KindRunCovers = "run-covers"
	// KindKeeper is an informational item: the step the keeper watch covering a goal is in, and
	// the keeper work queued or running on the goal's tasks.
	KindKeeper = "keeper"
	// KindBattery is an informational item: the battery decision caps or holds work. Its What
	// names the state; its Command is what lifts it (plug in, or the config change).
	KindBattery = "battery"
	// KindUnreachable is an informational item: the API or origin cannot be reached and the live
	// run holds all agents and publishing. It has no Command and no Key.
	KindUnreachable = "unreachable"
	// KindHost is an informational item: the host workers run on does not work and the live run
	// starts no task until it does. It has no Command and no Key.
	KindHost = "host"
	// KindRunStale is the item of a live run that uses an older mill binary or config: restart it.
	KindRunStale = "run-stale"
	// KindRestackWait is an informational item: a task waiting to restack because its parent has
	// not moved onto its new base yet. It has no Command and no Key.
	KindRestackWait = "restack-wait"
)

// HookRunKey is the TUI key that re-runs the publish hook of a hook-failed item.
const HookRunKey = "H"

var kindOrder = map[string]int{KindApprovePlan: 0, KindDecide: 1, KindStuck: 2, KindRunGoal: 3, KindRunStopped: 3, KindUncovered: 3, KindApproveTask: 4, KindOutOfScope: 4,
	KindStaleMerges: 5, KindNoWatch: 5, KindMerge: 6, KindHookFailed: 6, KindNoCI: 6, KindPRComments: 7, KindNotesPR: 8,
	KindMoving: 9, KindRunCovers: 9, KindKeeper: 9, KindBattery: 9, KindUnreachable: 9, KindHost: 9,
	KindRunStale: 9, KindRestackWait: 9, KindBaseRed: 9}

// staleMergesAfter is the age past which a merge check is stale.
const staleMergesAfter = 5 * time.Minute

// rateLimitedPrefix is the block reason of an informational state: a run paused at a usage
// limit. A task held by a rejected dependency (held_by) is informational too: the decision
// is on that dependency.
const rateLimitedPrefix = "rate limited:"

// unreachablePrefix is the block reason of a task held while the API or origin cannot be
// reached: informational too, the run hold item says it.
const unreachablePrefix = "unreachable:"

// CINone is the CI state of a merge item without a recorded status.
const CINone = "unknown"

// Item is one thing that waits for the operator.
type Item struct {
	Kind    string `json:"kind"`
	GoalID  string `json:"goal_id"`
	TaskID  string `json:"task_id,omitempty"` // empty for goal-level items
	Title   string `json:"title,omitempty"`   // the task title, or the goal title for approve-plan items
	What    string `json:"what"`              // short imperative, without the task id or title
	Reason  string `json:"reason,omitempty"`  // why, for sent-back, blocked and failed tasks
	Command string `json:"command"`           // the CLI command that does it
	Key     string `json:"key"`               // the TUI key that does it
	PRURL   string `json:"pr_url,omitempty"`
	CI      string `json:"ci,omitempty"`
	Round   int    `json:"round,omitempty"`
	// ClearKind is the kind of condition that clears a blocked or failed task
	// (store.BlockClear.Kind) and Clears says it (blockclear.Describe); set on their decide
	// items only. A self-clearing block's item is informational.
	ClearKind string `json:"clear_kind,omitempty"`
	Clears    string `json:"clears,omitempty"`
	// Mergeable is true for a merge item that is safe to merge (MergeWait is ""). A waiting
	// merge item is informational and lists the unlanded parent tasks it waits for.
	Mergeable bool     `json:"mergeable,omitempty"`
	WaitsFor  []string `json:"waits_for,omitempty"`
	Repo      string   `json:"repo,omitempty"`      // the repository root; set by ComputeAll only
	PRNumber  int      `json:"pr_number,omitempty"` // the task's own PR; 0 when none is known
	// Info is true for an item that needs nothing from the operator: its Command and Key are
	// empty (a battery item keeps its Command: how to lift the limit).
	Info bool `json:"info,omitempty"`
	// NoPR is true for a task item whose task has no PR; a hook-failed item says so itself.
	NoPR bool `json:"-"`
	// CILabel is what listings print for the CI state of a merge item: "ci-green" or "ci-red"
	// when the task has that status, else "CI running"; "" when no CI status is recorded.
	CILabel string `json:"-"`
	// The step of the keeper watch that covers the goal, what it waits on and since when
	// (RFC 3339), and the keeper work queued ("queued: CI fixer for g1/a") or running
	// ("running: gate g1/b") on the goal's tasks; set on keeper items only.
	KeeperStep      string   `json:"keeper_step,omitempty"`
	KeeperWaitsOn   string   `json:"keeper_waits_on,omitempty"`
	KeeperStepSince string   `json:"keeper_step_since,omitempty"`
	KeeperWork      []string `json:"keeper_work,omitempty"`
	// KeeperSince is KeeperStepSince as a time, for listings.
	KeeperSince time.Time `json:"-"`
	// hidden is true for a merge item that is not listed because CI has not reported yet. It
	// still counts as an open PR of its goal.
	hidden bool
}

// Subject names what the item is about, as listings print it before What: the task id with
// its PR number or "no PR yet", the goal id of a goal-level item, or "notes PR #N".
func (it Item) Subject() string {
	switch {
	case it.Kind == KindNotesPR:
		return fmt.Sprintf("notes PR #%d", it.PRNumber)
	case it.Kind == KindBattery:
		return "battery"
	case it.Kind == KindUnreachable:
		return "network"
	case it.Kind == KindHost:
		return "host"
	case it.Kind == KindRunStale:
		return "run"
	case it.TaskID == "":
		return it.GoalID
	case it.PRNumber > 0:
		return fmt.Sprintf("%s #%d", it.TaskID, it.PRNumber)
	case it.NoPR:
		return it.TaskID + " no PR yet"
	}
	return it.TaskID
}

// Options configures Compute.
type Options struct {
	// Base is the branch a PR without a recorded target and without an open parent targets.
	Base string
	// AutoPublish is true when verified tasks are published without an approval; then no
	// approve-task items are listed.
	AutoPublish bool
	// RunGoals reports whether a live `mill run` works on the goal; nil means none does.
	RunGoals func(goalID string) bool
	// RunPID is the process of that `mill run`.
	RunPID int
	// Root is the repository root whose run hold is read; "" reads none. ComputeAll sets it to
	// the root of each repository. Root also says the caller probed the run lock of that
	// repository into RunGoals (nil: no live run): then each goal with unfinished work
	// (Unfinished) that no live run covers gets an uncovered item, unless another item of the
	// goal already offers its `mill run`. With Root "" none is listed.
	Root string
	// Moving returns the live move phase of the task, "" when it is not being moved; nil means
	// no task is.
	Moving func(taskID string) string
	// LiveClaim reports whether a live run claims the task; nil means that is not checked and
	// no stuck items are listed.
	LiveClaim func(taskID string) bool
	// MergeCheckedAt is when merges were last checked; MergeChecked is false when they never
	// were.
	MergeCheckedAt time.Time
	MergeChecked   bool
	// Now is the clock the age of the merge check is measured with; nil means the age is not
	// checked and no stale-merges items are listed.
	Now func() time.Time
	// Watch returns the keeper watch that covers the goal, false when none does; nil means
	// watches are not checked and no no-watch items are listed.
	Watch func(goalID string) (store.KeeperWatch, bool)
	// KeeperWork is the queued and running keeper work; items for tasks of a listed goal are
	// shown on its keeper item.
	KeeperWork []store.KeeperWork
	// Scheduler reports whether a live scheduler (`mill run`) watches the goal: it holds the run
	// lock and is not limited to one task. Such a goal has no no-watch or stale-merges item; nil
	// means no scheduler runs.
	Scheduler func(goalID string) bool
	// BaseConflicts returns the files in which the published head of the task conflicts with
	// the tip of the base branch; nil means that is not checked.
	BaseConflicts func(ctx context.Context, taskID string) ([]string, error)
	// CIHook is true when a CI status hook is configured, so CI results can be recorded; then a
	// merge item is listed only when its task has a CI status record.
	CIHook bool
	// CIStartGrace is how long after a push the forge may take to report any CI status; a
	// published task with none after it gets a no-ci item. It is used with Now: when either is
	// unset no no-ci item is listed.
	CIStartGrace time.Duration
	// Forge names where PRs are merged: "GitHub", "Bitbucket", or "" when unknown.
	Forge string
	// NotesPRs are the open notes PRs, listed after the goal items.
	NotesPRs []NotesPR
	// Battery is the battery decision when it caps or holds work; nil lists no battery item.
	Battery *Battery
	// DeadRun is a `mill run` that stopped without finishing; nil means none is known. A goal it
	// covers that no live run covers gets one run-stopped item in place of its run-goal and
	// uncovered items.
	DeadRun *DeadRun
	// StaleRun is a live `mill run` on an older mill binary or config; nil lists no run-stale item.
	StaleRun *StaleRun
}

// DeadRun is a `mill run` that stopped.
type DeadRun struct {
	PID   int
	RunID string
	// Goals are the goals the run worked on; nil means every goal.
	Goals     []string
	StoppedAt time.Time
	// Log is the run log's path, "" when none was recorded; LogTail is its last lines.
	Log     string
	LogTail []string
}

// covers reports whether the dead run worked on goalID.
func (d *DeadRun) covers(goalID string) bool {
	return d != nil && (d.Goals == nil || slices.Contains(d.Goals, goalID))
}

// runStoppedItem is the run-stopped item of goal g with pending waiting tasks.
func runStoppedItem(d *DeadRun, g store.Goal, pending int) Item {
	waiting := ""
	switch {
	case pending == 1:
		waiting = "; 1 task waits for a run"
	case pending > 1:
		waiting = fmt.Sprintf("; %d tasks wait for a run", pending)
	}
	reason := "no run log recorded"
	if d.Log != "" {
		reason = strings.Join(d.LogTail, "\n")
	}
	return Item{Kind: KindRunStopped, GoalID: g.ID, Title: g.Title,
		What: fmt.Sprintf("run of %s was interrupted at %s (pid %d)%s", g.ID,
			d.StoppedAt.UTC().Format("2006-01-02 15:04 UTC"), d.PID, waiting),
		Reason: reason, Command: "mill run " + g.ID, Key: "R"}
}

// StaleRun is a live `mill run` that uses an older mill binary or config than the installed one.
type StaleRun struct {
	PID int
	// Goals are the goals the run works on; nil means every goal.
	Goals   []string
	Started time.Time
	// Reason says what is older.
	Reason string
}

// staleRunItem is the run-stale item of the repository.
func staleRunItem(r *StaleRun) Item {
	goals, args := "every goal", ""
	if r.Goals != nil {
		goals = strings.Join(r.Goals, ", ")
		args = " " + strings.Join(r.Goals, " ")
	}
	return Item{Kind: KindRunStale,
		What: fmt.Sprintf("the run of %s uses an older mill binary (started %s): restart it", goals,
			r.Started.UTC().Format("2006-01-02 15:04 UTC")),
		Reason:  r.Reason,
		Command: fmt.Sprintf("kill %d, then mill run%s", r.PID, args)}
}

// Battery is a battery state that caps or holds work.
type Battery struct {
	// What names the state and its limit.
	What string
	// Lift names the command or config change that lifts it.
	Lift string
}

// NotesPR is an open notes PR.
type NotesPR struct {
	Number int
	Branch string
	URL    string
	Title  string
}

// Compute lists the items that wait for an operator decision: goals newest first, then by
// kind (approve-plan, decide, stuck, run-goal, approve-task, stale-merges or
// no-watch, merge or hook-failed, pr-comments, then the informational moving and run-covers),
// then by round and task id; notes PR items come last.
// Informational states (running, queued behind a dependency, paused at a usage limit,
// approved and queued, landed, dropped) are not listed. Compute only reads the store.
func Compute(ctx context.Context, s *store.Store, opts Options) ([]Item, error) {
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list goals: %w", err)
	}
	return compute(ctx, s, opts, goals)
}

// ErrSkipRepo, returned (or wrapped) by the optsFor function of ComputeAll, skips that
// repository; the caller reports why.
var ErrSkipRepo = errors.New("repository skipped")

// ComputeAll lists the items of every repository recorded in s, ordered by repository root and
// within a repository as Compute orders them. Each repository's items are computed from its
// own goals with the Options optsFor returns for it, and carry its root in Item.Repo. When
// optsFor returns an error wrapping ErrSkipRepo the repository is left out; any other error
// fails ComputeAll. Goals without a recorded repository are not listed. Pass a store that is
// not scoped to a repository.
func ComputeAll(ctx context.Context, s *store.Store, optsFor func(store.Repo) (Options, error)) ([]Item, error) {
	repos, err := s.Repos(ctx)
	if err != nil {
		return nil, err
	}
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list goals: %w", err)
	}
	out := []Item{}
	for _, r := range repos {
		opts, err := optsFor(r)
		if errors.Is(err, ErrSkipRepo) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if opts.Root == "" {
			opts.Root = r.Root
		}
		var own []store.Goal
		for _, g := range goals {
			if g.Repo.Root == r.Root {
				own = append(own, g)
			}
		}
		items, err := compute(ctx, s, opts, own)
		if err != nil {
			return nil, fmt.Errorf("repository %s: %w", r.Root, err)
		}
		for _, it := range items {
			it.Repo = r.Root
			out = append(out, it)
		}
	}
	return out, nil
}

// compute lists the items of goals (in creation order); merge items of other goals are left
// out.
func compute(ctx context.Context, s *store.Store, opts Options, goals []store.Goal) ([]Item, error) {
	doc, err := waves.Compute(ctx, s, opts.Base, "")
	if err != nil {
		return nil, fmt.Errorf("compute the merge rounds: %w", err)
	}
	merges := map[string][]Item{}
	labels, reviews := map[string]string{}, map[string]string{}
	for _, r := range doc.Rounds {
		for _, t := range r.Tasks {
			labels[t.TaskID] = prLabel(t.TaskID, t.PRURL)
			reviews[t.TaskID] = t.ReviewBranch
		}
	}
	for _, r := range doc.Rounds {
		for _, t := range r.Tasks {
			it, err := mergeItem(ctx, s, opts, r.Round, t, labels, reviews)
			if err != nil {
				return nil, err
			}
			merges[t.GoalID] = append(merges[t.GoalID], it)
		}
	}

	var out []Item
	for i := len(goals) - 1; i >= 0; i-- {
		g := goals[i]
		var items []Item
		if g.Status == store.GoalDraft {
			ok, err := hasPlan(g)
			if err != nil {
				return nil, err
			}
			if ok {
				items = append(items, Item{Kind: KindApprovePlan, GoalID: g.ID, Title: g.Title,
					What:    "approve the plan",
					Command: "mill plan approve " + g.ID, Key: "A"})
			}
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of %s: %w", g.ID, err)
		}
		titles := map[string]string{}
		moving := map[string]bool{}
		pending := 0
		published := false
		for _, t := range tasks {
			titles[t.ID] = t.Title
			published = published || store.IsPublished(t.Status)
			if t.Status == store.TaskPending && !t.SentBack {
				pending++
			}
			if opts.Moving != nil {
				if phase := opts.Moving(t.ID); phase != "" {
					moving[t.ID] = true
					items = append(items, Item{Kind: KindMoving, GoalID: g.ID, TaskID: t.ID, Title: t.Title,
						What: phase, Info: true})
				}
			}
			if t.Status == store.TaskRunning && opts.LiveClaim != nil && !opts.LiveClaim(t.ID) && !moving[t.ID] {
				items = append(items, Item{Kind: KindStuck, GoalID: g.ID, TaskID: t.ID, Title: t.Title,
					What: "stuck: no run is working on it", Command: "mill run " + g.ID, Key: "R"})
			}
			it, ok, err := taskItem(ctx, s, g.ID, t, opts.AutoPublish)
			if err != nil {
				return nil, err
			}
			if ok && !moving[t.ID] {
				items = append(items, it)
			}
			rw, ok, err := restackWaitItem(ctx, s, g.ID, t)
			if err != nil {
				return nil, err
			}
			if ok && !moving[t.ID] {
				items = append(items, rw)
			}
			oos, err := outOfScopeItems(ctx, s, g.ID, t)
			if err != nil {
				return nil, err
			}
			items = append(items, oos...)
			pc, ok, err := prCommentsItem(ctx, s, g.ID, t)
			if err != nil {
				return nil, err
			}
			if ok {
				items = append(items, pc)
			}
		}
		dead := opts.DeadRun.covers(g.ID) && !(opts.RunGoals != nil && opts.RunGoals(g.ID))
		stopped := false
		if pending > 0 && runnable(g.Status) {
			if dead {
				stopped = true
			} else {
				items = append(items, pendingItem(opts, g, pending))
			}
		}
		if it, ok, err := uncoveredItem(ctx, s, opts, g, tasks); err != nil {
			return nil, err
		} else if ok && !offersRun(items, g.ID) {
			if dead {
				stopped = true
			} else {
				items = append(items, it)
			}
		}
		if stopped {
			items = append(items, runStoppedItem(opts.DeadRun, g, pending))
		}
		unwatched := false
		if published && g.Status != store.GoalLanded && !stopped {
			var it Item
			if it, unwatched = noWatch(opts, g); unwatched {
				items = append(items, it)
			}
		}
		if it, ok := keeperItem(opts, g, tasks); ok {
			items = append(items, it)
		}
		// A no-watch item already says that merges are not checked.
		if what, ok := staleMerges(opts); ok && !unwatched && !scheduled(opts, g.ID) && len(merges[g.ID]) > 0 {
			items = append(items, Item{Kind: KindStaleMerges, GoalID: g.ID, Title: g.Title,
				What: what, Command: "mill run " + g.ID, Key: "R"})
		}
		for _, it := range merges[g.ID] {
			if moving[it.TaskID] || it.hidden {
				continue
			}
			it.Title = titles[it.TaskID]
			items = append(items, it)
		}
		slices.SortStableFunc(items, func(a, b Item) int {
			return cmp.Or(cmp.Compare(kindOrder[a.Kind], kindOrder[b.Kind]),
				cmp.Compare(a.Round, b.Round), cmp.Compare(a.TaskID, b.TaskID))
		})
		for i := range items {
			if err := setPR(ctx, s, &items[i]); err != nil {
				return nil, err
			}
		}
		out = append(out, items...)
	}
	for _, n := range opts.NotesPRs {
		out = append(out, Item{Kind: KindNotesPR, Title: n.Title, What: "merge when ready",
			Command: forgeMerge(opts.Forge, n.Number), PRURL: n.URL, PRNumber: n.Number})
	}
	if opts.Root != "" && opts.RunPID > 0 {
		h, ok, err := s.RunHold(ctx, opts.Root)
		if err != nil {
			return nil, err
		}
		switch {
		case !ok || h.PID != opts.RunPID:
		case h.Kind == store.RunHoldUnreachable:
			out = append([]Item{{Kind: KindUnreachable, Info: true,
				What: fmt.Sprintf("the API or origin cannot be reached since %s: no agent starts or publishes until it can (%s)",
					h.Since.UTC().Format(time.RFC3339), h.What)}}, out...)
		case h.Kind == store.RunHoldHost:
			out = append([]Item{{Kind: KindHost, Info: true, What: HostWhat(h)}}, out...)
		}
	}
	if it, ok, err := baseRedItem(ctx, s, opts, goals); err != nil {
		return nil, err
	} else if ok {
		out = append([]Item{it}, out...)
	}
	if b := opts.Battery; b != nil {
		out = append([]Item{{Kind: KindBattery, What: b.What, Command: b.Lift, Info: true}}, out...)
	}
	if r := opts.StaleRun; r != nil {
		out = append([]Item{staleRunItem(r)}, out...)
	}
	return out, nil
}

// keeperItem is the informational item of goal g with the step of the watch that covers it
// and the keeper work on its tasks; ok is false when there is neither.
func keeperItem(opts Options, g store.Goal, tasks []store.Task) (it Item, ok bool) {
	it = Item{Kind: KindKeeper, GoalID: g.ID, Title: g.Title, Info: true}
	if opts.Watch != nil {
		if w, found := opts.Watch(g.ID); found && w.Step != "" {
			it.KeeperStep, it.KeeperWaitsOn, it.KeeperSince = w.Step, w.WaitsOn, w.StepSince
			if !w.StepSince.IsZero() {
				it.KeeperStepSince = w.StepSince.UTC().Format(time.RFC3339)
			}
		}
	}
	own := map[string]bool{}
	for _, t := range tasks {
		own[t.ID] = true
	}
	for _, w := range opts.KeeperWork {
		if !own[w.TaskID] || (w.State != store.KeeperWorkQueued && w.State != store.KeeperWorkRunning) {
			continue
		}
		what := "gate"
		if w.Kind == store.KeeperWorkCIFix {
			what = "CI fixer for"
		}
		if w.Kind == store.KeeperWorkCIFix && w.State == store.KeeperWorkRunning && w.StartedAt.IsZero() {
			line := "waiting: CI fixer for " + w.TaskID
			if w.Waiting != "" {
				line += " (" + w.Waiting + ")"
			}
			it.KeeperWork = append(it.KeeperWork, line)
		} else if w.Kind == store.KeeperWorkGate {
			it.KeeperWork = append(it.KeeperWork, fmt.Sprintf("%s: gate %s", w.State, w.TaskID))
		} else {
			it.KeeperWork = append(it.KeeperWork, fmt.Sprintf("%s: %s %s", w.State, what, w.TaskID))
		}
	}
	if it.KeeperStep == "" && len(it.KeeperWork) == 0 {
		return Item{}, false
	}
	it.What = "the keeper is working"
	return it, true
}

// pendingItem is the item of goal g with pending tasks: informational when a live `mill run`
// covers the goal, else the run-goal item.
func pendingItem(opts Options, g store.Goal, pending int) Item {
	tasks := fmt.Sprintf("%d tasks wait", pending)
	if pending == 1 {
		tasks = "1 task waits"
	}
	if opts.RunGoals != nil && opts.RunGoals(g.ID) {
		return Item{Kind: KindRunCovers, GoalID: g.ID, Title: g.Title, Info: true,
			What: fmt.Sprintf("%s; the running mill run (pid %d) covers this goal", tasks, opts.RunPID)}
	}
	return Item{Kind: KindRunGoal, GoalID: g.ID, Title: g.Title,
		What: tasks + " for a run", Command: "mill run " + g.ID, Key: "R"}
}

// scheduled reports whether a live scheduler watches the goal.
func scheduled(opts Options, goalID string) bool {
	return opts.Scheduler != nil && opts.Scheduler(goalID)
}

// staleMerges is the What of a stale-merges item when the merge check is more than
// staleMergesAfter old or was never made; ok is false when it is recent or opts.Now is nil.
func staleMerges(opts Options) (what string, ok bool) {
	if opts.Now == nil {
		return "", false
	}
	if !opts.MergeChecked {
		return "merges never checked", true
	}
	age := opts.Now().Sub(opts.MergeCheckedAt)
	if age <= staleMergesAfter {
		return "", false
	}
	return fmt.Sprintf("merges last checked %d minutes ago", int(age/time.Minute)), true
}

// noWatch is the no-watch item of goal g; ok is false when opts.Watch is nil or the watch
// that covers g is live and its last pass did not fail.
func noWatch(opts Options, g store.Goal) (it Item, ok bool) {
	if opts.Watch == nil {
		return Item{}, false
	}
	if scheduled(opts, g.ID) {
		return Item{}, false // mill run keeps the goal
	}
	w, found := opts.Watch(g.ID) // w is zero when none covers the goal
	failed := w.PassError != "" && !w.PassRunning
	if found && w.Live && !failed {
		return Item{}, false
	}
	what := "no keeper watch: merges and CI are not checked"
	if failed {
		what = "keeper pass failed"
	}
	last := w.PassEndedAt
	if w.PassStartedAt.After(last) {
		last = w.PassStartedAt
	}
	if !last.IsZero() && opts.Now != nil {
		what += fmt.Sprintf("; last pass %d minutes ago", int(opts.Now().Sub(last)/time.Minute))
	}
	return Item{Kind: KindNoWatch, GoalID: g.ID, Title: g.Title, What: what, Reason: w.PassError,
		Command: "mill keep " + g.ID + " --watch", Key: "k"}, true
}

// forgeMerge is the command that merges PR number n on forge: "merge #N on GitHub", with
// "the PR" when n is 0 and "the forge" when forge is unknown.
func forgeMerge(forge string, n int) string {
	pr := "the PR"
	if n > 0 {
		pr = fmt.Sprintf("#%d", n)
	}
	if forge == "" {
		forge = "the forge"
	}
	return "merge " + pr + " on " + forge
}

// setPR records on a task item the number of the task's PR, or that it has none.
func setPR(ctx context.Context, s *store.Store, it *Item) error {
	if it.TaskID == "" || it.Kind == KindHookFailed {
		return nil // a hook-failed item says itself that no PR was opened
	}
	url, err := taskPRURL(ctx, s, it.TaskID)
	if err != nil {
		return err
	}
	it.PRNumber = waves.PRNumber(url)
	it.NoPR = url == ""
	return nil
}

// taskPRURL is the PR URL the hooks of task id printed (its branch's pr_url); "" when none
// did or the task has no branch.
func taskPRURL(ctx context.Context, s *store.Store, id string) (string, error) {
	br, err := s.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the branch of %s for its PR: %w", id, err)
	}
	return br.PRURL, nil
}

// runnable reports whether a goal in status st is approved for running: not a draft, not done
// and not landed.
func runnable(st string) bool {
	return st != store.GoalDraft && st != store.GoalDone && st != store.GoalLanded
}

// hasPlan reports whether a draft goal has a plan with tasks to approve; a goal still being
// planned has none.
func hasPlan(g store.Goal) (bool, error) {
	if len(g.Plan) == 0 {
		return false, nil
	}
	var p struct {
		Tasks []json.RawMessage `json:"tasks"`
	}
	if err := json.Unmarshal(g.Plan, &p); err != nil {
		return false, fmt.Errorf("goal %s has a corrupt plan: %w; run `mill plan show %s`", g.ID, err, g.ID)
	}
	return len(p.Tasks) > 0, nil
}

// taskItem is the approve-task or decide item of t; ok is false when t needs nothing. With
// autoPublish a verified task needs nothing: it is queued or being published.
func taskItem(ctx context.Context, s *store.Store, goalID string, t store.Task, autoPublish bool) (Item, bool, error) {
	switch t.Status {
	case store.TaskVerified:
		if t.Approved || autoPublish {
			return Item{}, false, nil // approved and queued to publish
		}
		return Item{Kind: KindApproveTask, GoalID: goalID, TaskID: t.ID, Title: t.Title,
			What:    "approve for publishing",
			Command: "mill review approve " + t.ID, Key: "a"}, true, nil
	case store.TaskPending:
		if !t.SentBack {
			return Item{}, false, nil // ready or queued behind a dependency
		}
		reason, err := statusReason(ctx, s, t)
		if err != nil {
			return Item{}, false, err
		}
		return Item{Kind: KindDecide, GoalID: goalID, TaskID: t.ID, Reason: reason,
			Title: t.Title, What: "retry with the findings, or drop",
			Command: "mill run " + goalID, Key: "r"}, true, nil
	case store.TaskBlocked, store.TaskFailed:
		if strings.HasPrefix(t.Reason, rateLimitedPrefix) || strings.HasPrefix(t.Reason, unreachablePrefix) || (t.HeldBy != "" && t.HeldBy != t.ID) {
			return Item{}, false, nil
		}
		reason, err := statusReason(ctx, s, t)
		if err != nil {
			return Item{}, false, err
		}
		if t.HeldBy == t.ID {
			// A rejected task: --retry-blocked leaves it as it is; reopening releases it.
			return Item{Kind: KindDecide, GoalID: goalID, TaskID: t.ID, Reason: reason,
				Title: t.Title, What: "reopen it once the rejection is addressed, or drop",
				Command: "mill review reopen " + t.ID}, true, nil
		}
		c, err := clearOf(ctx, s, t)
		if err != nil {
			return Item{}, false, err
		}
		it := Item{Kind: KindDecide, GoalID: goalID, TaskID: t.ID, Reason: reason, Title: t.Title,
			ClearKind: c.Kind, Clears: blockclear.Describe(c)}
		if blockclear.SelfClearing(c) {
			// Nothing for the operator to do: the run retries it once the condition holds.
			it.What, it.Info = "blocked; "+it.Clears, true
			return it, true, nil
		}
		it.What = "fix the cause and retry, or drop; " + it.Clears
		it.Command, it.Key = "mill run "+goalID+" --retry-blocked", "r"
		return it, true, nil
	}
	return Item{}, false, nil
}

// clearOf is the condition that clears blocked or failed task t (blockclear.Of); a task that
// never branched is read with an empty branch.
func clearOf(ctx context.Context, s *store.Store, t store.Task) (store.BlockClear, error) {
	br, err := s.GetBranch(ctx, t.ID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.BlockClear{}, fmt.Errorf("read the branch of %s for what clears its block: %w", t.ID, err)
	}
	return blockclear.Of(t, br), nil
}

// HostWhat is the What of the host item of run hold h: "host does not work: <what>; task
// starts held since <time>".
func HostWhat(h store.RunHold) string {
	return fmt.Sprintf("host does not work: %s; task starts held since %s", h.What, h.Since.UTC().Format(time.RFC3339))
}

// outOfScopeItems are the out-of-scope items of t: one per verifier finding of its latest
// verification that was left to the task(s) owning the finding's file. They are listed while t
// is verified and not approved, and while at least one owner of the finding has not landed.
// The task itself goes on (gate, publish) as for any verified task.
func outOfScopeItems(ctx context.Context, s *store.Store, goalID string, t store.Task) ([]Item, error) {
	if t.Status != store.TaskVerified || t.Approved {
		return nil, nil
	}
	evs, err := s.TaskEvents(ctx, t.ID)
	if err != nil {
		return nil, fmt.Errorf("read the events of %s: %w", t.ID, err)
	}
	var ev *store.Event
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == "task-verdict" {
			break // the latest verification recorded no out-of-scope findings
		}
		if evs[i].Kind == "verifier-out-of-scope" {
			ev = &evs[i]
			break
		}
	}
	if ev == nil {
		return nil, nil
	}
	var d struct {
		Findings []prompt.Finding    `json:"findings"`
		Owners   map[string][]string `json:"owners"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		return nil, fmt.Errorf("corrupt verifier-out-of-scope event %d of %s: %w; check the mill database", ev.Seq, t.ID, err)
	}
	landed := map[string]bool{}
	var out []Item
	for _, f := range d.Findings {
		ids := d.Owners[f.File]
		open := len(ids) == 0 // an owner that is not recorded cannot be checked
		for _, id := range ids {
			done, ok := landed[id]
			if !ok {
				ot, err := s.GetTask(ctx, id)
				if err != nil {
					return nil, fmt.Errorf("read %s, owner of an out-of-scope finding of %s: %w", id, t.ID, err)
				}
				done = ot.Status == store.TaskLanded
				landed[id] = done
			}
			open = open || !done
		}
		if !open {
			continue
		}
		out = append(out, Item{Kind: KindOutOfScope, GoalID: goalID, TaskID: t.ID, Title: t.Title,
			What:    OutOfScopeLine(f, ids),
			Command: "mill review show " + t.ID + ", then mill review approve " + t.ID, Key: "a"})
	}
	return out, nil
}

// OutOfScopeLine renders one finding of a verifier-out-of-scope event: "verifier-out-of-scope:
// <finding> (owned by <ids>)", without the owners when none are recorded.
func OutOfScopeLine(f prompt.Finding, owners []string) string {
	line := "verifier-out-of-scope: " + f.String()
	if len(owners) > 0 {
		line += " (owned by " + strings.Join(owners, ", ") + ")"
	}
	return line
}

// prCommentsItem is the pr-comments item of t: one item for the new PR comments of a published
// task. Confirmed, sent and ignored comments need nothing; ok is false when t has no new comment.
func prCommentsItem(ctx context.Context, s *store.Store, goalID string, t store.Task) (Item, bool, error) {
	if !store.IsPublished(t.Status) {
		return Item{}, false, nil
	}
	comments, err := s.ListPRComments(ctx, t.ID)
	if err != nil {
		return Item{}, false, err
	}
	n := 0
	for _, c := range comments {
		if c.State == store.PRCommentNew {
			n++
		}
	}
	if n == 0 {
		return Item{}, false, nil
	}
	what := fmt.Sprintf("%d new PR comments", n)
	if n == 1 {
		what = "1 new PR comment"
	}
	url, err := taskPRURL(ctx, s, t.ID)
	if err != nil {
		return Item{}, false, err
	}
	return Item{Kind: KindPRComments, GoalID: goalID, TaskID: t.ID, Title: t.Title, What: what, PRURL: url}, true, nil
}

// statusReason is the reason of t's latest task-status event for its current status, else
// the reason stored on the task.
func statusReason(ctx context.Context, s *store.Store, t store.Task) (string, error) {
	evs, err := s.TaskEvents(ctx, t.ID)
	if err != nil {
		return "", fmt.Errorf("read the events of %s: %w", t.ID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "task-status" {
			continue
		}
		var d struct {
			Status string `json:"status"`
			Reason string `json:"reason"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", fmt.Errorf("corrupt task-status event %d of %s: %w; check the mill database", evs[i].Seq, t.ID, err)
		}
		if d.Status == t.Status && d.Reason != "" {
			return d.Reason, nil
		}
		break
	}
	return t.Reason, nil
}

// mergeItem is the merge item of an open review branch in merge round round, or its
// hook-failed item when its latest publish hook failed and opened no PR.
func mergeItem(ctx context.Context, s *store.Store, opts Options, round int, t waves.Task, labels, reviews map[string]string) (Item, error) {
	evs, err := s.TaskEvents(ctx, t.TaskID)
	if err != nil {
		return Item{}, fmt.Errorf("read the events of %s: %w", t.TaskID, err)
	}
	reason, failed, err := hook.PublishFailure(evs)
	if err != nil {
		return Item{}, fmt.Errorf("%s: %w; check the mill database", t.TaskID, err)
	}
	if failed {
		return Item{Kind: KindHookFailed, GoalID: t.GoalID, TaskID: t.TaskID,
			What: "PR not opened: " + reason, Command: "mill hook run " + t.TaskID,
			Key: HookRunKey, Round: round}, nil
	}
	if opts.Now != nil && opts.CIStartGrace > 0 {
		now := opts.Now()
		nr, none, err := cistatus.NoRunSincePush(ctx, s, t.TaskID, now, opts.CIStartGrace)
		if err != nil {
			return Item{}, err
		}
		if none {
			return Item{Kind: KindNoCI, GoalID: t.GoalID, TaskID: t.TaskID,
				What: fmt.Sprintf("no CI run since the push at %s (%s)", shortSha(nr.SHA),
					now.Sub(nr.PushedAt).Round(time.Minute)),
				Command: "mill task republish " + t.TaskID, PRURL: t.PRURL, CI: CINone, Round: round,
				WaitsFor: append([]string(nil), t.WaitFor...)}, nil
		}
	}
	ci := CINone
	rec, found, err := cistatus.Latest(ctx, s, t.TaskID)
	if err != nil {
		return Item{}, err
	}
	if !found && opts.CIHook {
		return Item{Kind: KindMerge, GoalID: t.GoalID, TaskID: t.TaskID, hidden: true}, nil
	}
	// A branch never recorded has no published sha: its CI is due.
	br, err := s.GetBranch(ctx, t.TaskID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return Item{}, fmt.Errorf("read the branch of %s: %w", t.TaskID, err)
	}
	task, err := s.GetTask(ctx, t.TaskID)
	if err != nil {
		return Item{}, fmt.Errorf("read task %s: %w", t.TaskID, err)
	}
	label, stale := "", false
	if found {
		// A record of an older head says nothing about this one: its CI is still due.
		stale = rec.SHA != br.PublishedSHA
		if stale {
			ci = "pending"
		} else if rec.State != "" {
			ci = rec.State
		}
		label = ciLabel(task.Status, ci)
		if label == store.TaskCIGreen {
			wait, err := MergeOrderWait(ctx, s, t.TaskID)
			if err != nil {
				return Item{}, err
			}
			label = CIGreenLabel(wait)
		}
	}
	note := ""
	if found && !stale {
		nothing, err := ciFixFoundNothing(evs, t.TaskID, rec.Seq)
		if err != nil {
			return Item{}, err
		}
		if nothing {
			note = "; CI fixer found nothing to change"
		}
	}
	facts := mergeFacts(opts, t, br, task, rec, found, labels, reviews)
	if err := redFacts(ctx, s, evs, t.TaskID, &facts); err != nil {
		return Item{}, err
	}
	if found {
		ready, err := markedReadyAfter(evs, t.TaskID, br.PublishedSHA, rec.Seq)
		if err != nil {
			return Item{}, err
		}
		if ready {
			// The keeper marked the PR ready after the forge last reported it a draft.
			facts.DraftKnown, facts.Draft = true, false
		}
	}
	if wait := MergeWait(facts); wait != "" {
		if facts.RedSHA != "" && facts.CIFixFailed != "" && facts.RerunReason == "" && !facts.CIFixActive && len(facts.Unlanded) == 0 &&
			facts.TargetBranch == facts.BaseBranch {
			// The CI fix failed: the operator decides what to do with the red head.
			return Item{Kind: KindMerge, GoalID: t.GoalID, TaskID: t.TaskID, What: wait + note,
				Command: "mill task show " + t.TaskID, PRURL: t.PRURL, CI: ci, CILabel: label, Round: round,
				WaitsFor: append([]string(nil), t.WaitFor...)}, nil
		}
		return Item{Kind: KindMerge, GoalID: t.GoalID, TaskID: t.TaskID, What: wait + note,
			PRURL: t.PRURL, CI: ci, CILabel: label, Round: round, Info: true,
			WaitsFor: append([]string(nil), t.WaitFor...)}, nil
	}
	what := "review and merge"
	command := forgeMerge(opts.Forge, waves.PRNumber(t.PRURL))
	if opts.BaseConflicts != nil && t.TargetBranch == opts.Base {
		files, err := opts.BaseConflicts(ctx, t.TaskID)
		if err != nil {
			return Item{}, fmt.Errorf("check %s against %s: %w; fix the repository and retry", t.TaskID, opts.Base, err)
		}
		if len(files) > 0 {
			// A published task cannot be rebased with `mill task rebase`; the keeper restacks it.
			what = "conflicts with " + opts.Base + " in " + strings.Join(files, ", ") + "; rebase it"
			command = "mill keep"
		}
	}
	return Item{Kind: KindMerge, GoalID: t.GoalID, TaskID: t.TaskID, What: what + note,
		Command: command, Key: "m", PRURL: t.PRURL, CI: ci, CILabel: label, Round: round,
		Mergeable: true}, nil
}

// mergeFacts are the MergeFacts of open review branch t of task with branch br: rec is its
// latest CI record (found false when none is). labels name the PRs of the open review
// branches and reviews their review branches, by task id. A PR stacked on the open review
// branch of an unlanded dependency must target that branch; any other PR the base branch.
func mergeFacts(opts Options, t waves.Task, br store.Branch, task store.Task, rec cistatus.Record, found bool, labels, reviews map[string]string) MergeFacts {
	f := MergeFacts{Open: true, TargetBranch: t.TargetBranch, BaseBranch: opts.Base,
		PublishedSha: br.PublishedSHA, TaskStatus: task.Status, Mergeable: rec.Mergeable}
	if found {
		f.CIState, f.CISha = rec.State, rec.SHA
		if rec.Draft != nil {
			f.DraftKnown, f.Draft = true, *rec.Draft
		}
	}
	for _, p := range t.WaitFor {
		pr := strings.TrimPrefix(labels[p], "PR ")
		if !strings.HasPrefix(pr, "#") {
			pr = ""
		}
		d := UnlandedDep{Task: p, PRLabel: pr}
		// The parent whose review branch the PR targets comes first: it is the one to land.
		if r, ok := reviews[p]; ok && r != "" && r == t.TargetBranch {
			f.BaseBranch = t.TargetBranch
			f.Unlanded = append([]UnlandedDep{d}, f.Unlanded...)
			continue
		}
		f.Unlanded = append(f.Unlanded, d)
	}
	for _, w := range opts.KeeperWork {
		if w.Kind == store.KeeperWorkCIFix && w.TaskID == t.TaskID &&
			(w.State == store.KeeperWorkQueued || w.State == store.KeeperWorkRunning) {
			f.CIFixActive = true
		}
	}
	return f
}

// redFacts fills the red record of f, the merge facts of task id with events evs: the latest
// final ci-status event when it is a failure at the published head, or at an older head the
// CI fixer works on or that is re-tested on a new base (a ci-stale-base event names
// it and the task was re-published since). The event kinds are the keeper's CIStaleBaseEvent
// and "task-published".
func redFacts(ctx context.Context, s *store.Store, evs []store.Event, id string, f *MergeFacts) error {
	var red struct {
		seq    int64
		at     time.Time
		sha    string
		checks []string
	}
	for _, e := range evs {
		if e.Kind != cistatus.Event {
			continue
		}
		var d struct {
			SHA    string             `json:"sha"`
			State  string             `json:"state"`
			Checks []hook.StatusCheck `json:"checks"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		switch d.State {
		case "success":
			red.seq, red.sha = 0, ""
		case "failure":
			red.seq, red.at, red.sha, red.checks = e.Seq, e.At, d.SHA, nil
			for _, c := range d.Checks {
				if c.State == "failure" && c.Name != "" {
					red.checks = append(red.checks, c.Name)
				}
			}
		}
	}
	if red.sha == "" {
		return nil
	}
	stale, target := false, ""
	for _, e := range evs {
		if e.Seq <= red.seq || (e.Kind != "ci-stale-base" && e.Kind != "task-published") {
			continue
		}
		var d struct {
			SHA    string `json:"sha"`
			Target string `json:"target"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if e.Kind == "ci-stale-base" && d.SHA == red.sha {
			target, stale = d.Target, false
		} else if e.Kind == "task-published" && target != "" && d.SHA == f.PublishedSha && d.SHA != red.sha {
			stale = true
		}
	}
	w, ok, err := s.LatestEndedKeeperWork(ctx, store.KeeperWorkCIFix, id)
	if err != nil {
		return err
	}
	failed := ""
	if ok && w.State == store.KeeperWorkFailed && !w.EndedAt.Before(red.at) {
		failed = w.Outcome
		if failed == "" {
			failed = "no reason recorded"
		}
	}
	if red.sha != f.PublishedSha && !f.CIFixActive && !stale {
		// An older head's failure says nothing about the published head.
		return nil
	}
	f.RedSHA, f.RedChecks, f.CIFixFailed = red.sha, red.checks, failed
	f.StaleBaseRerun, f.StaleTarget = stale, target
	for _, e := range evs {
		if e.Seq <= red.seq || e.Kind != "ci-rerun" {
			continue
		}
		var d store.CIRerunData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.SHA == red.sha && red.sha == f.PublishedSha && (d.Reason == store.CIRerunReasonUnreachable || d.Reason == store.CIRerunReasonKnownFlaky) {
			f.RerunReason = d.Reason
		}
	}
	return nil
}

// markedReadyAfter reports whether evs hold a marked-ready event of task id for the published
// head sha that is newer than the ci-status event seq. The event kind is the keeper's
// MarkedReadyEvent.
func markedReadyAfter(evs []store.Event, id, sha string, seq int64) (bool, error) {
	for _, e := range evs {
		if e.Kind != "marked-ready" || e.Seq <= seq {
			continue
		}
		var d struct {
			Head string `json:"head"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return false, fmt.Errorf("corrupt marked-ready event %d of %s: %w; check the mill database", e.Seq, id, err)
		}
		if d.Head == sha {
			return true, nil
		}
	}
	return false, nil
}

// ciLabel is the CILabel of a merge item whose task has status and whose published head has CI
// state ci.
func ciLabel(status, ci string) string {
	switch {
	case status == store.TaskCIGreen && ci == "success":
		return store.TaskCIGreen
	case status == store.TaskCIRed && ci == "failure":
		return store.TaskCIRed
	}
	return "CI running"
}

// ciFixFoundNothing reports whether the latest CI fix of task id acted on the ci-status event
// seq (the task's latest) and committed nothing. The event kinds are the keeper's
// CIFixStartedEvent and CIFixNothingEvent.
func ciFixFoundNothing(evs []store.Event, id string, seq int64) (bool, error) {
	for i := len(evs) - 1; i >= 0; i-- {
		e := evs[i]
		if e.Kind != "ci-fix-started" && e.Kind != "ci-fix-nothing" {
			continue
		}
		var d struct {
			Seq int64 `json:"seq"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		// Newest first: a started fix without a later nothing event is still open or changed something.
		return e.Kind == "ci-fix-nothing" && d.Seq == seq, nil
	}
	return false, nil
}

// prLabel names a PR in merge advice: "PR #514" when the URL carries a number, else the URL,
// else the task id.
func prLabel(taskID, url string) string {
	ref := waves.MfgPRRef(taskID, url)
	if strings.HasPrefix(ref, "#") {
		return "PR " + ref
	}
	return ref
}
