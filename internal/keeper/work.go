package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// The reasons of the ci-fix keeper work a pass queues, each followed by the full commit id it
// is about: a CI failure of the task's published head, or its gate red at its head after the
// sync restacked it.
const (
	ciFixReasonCI   = "CI failed at "
	ciFixReasonGate = "gate red at "
)

// gateReasonHead, followed by the full commit id of the recorded head, is the reason of the
// gate keeper work a pass queues for a restacked task.
const gateReasonHead = "restacked to "

// QueuedWork is keeper work a pass queued instead of running it. Queued is false when an item
// of the same kind for the task was already queued or running: ID is that item.
type QueuedWork struct {
	ID     int64
	Kind   string
	TaskID string
	Reason string
	Queued bool
}

// WorkOutcome is what RunWork did with an item of keeper work.
type WorkOutcome struct {
	// Ran is false when the task no longer needed the work: Outcome says why.
	Ran bool
	// Outcome says what was done, or why nothing was.
	Outcome string
	// Result is what the work did, as in a pass.
	Result Result
}

// queueCIFix queues the CI fixer of task id for reason as keeper work and reports it.
func (k *keeper) queueCIFix(ctx context.Context, id, reason string) error {
	wid, queued, err := k.Store.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandCIFix, TaskID: id, Reason: reason}, k.now())
	if err != nil {
		return err
	}
	k.res.Queued = append(k.res.Queued, QueuedWork{ID: wid, Kind: store.CommandCIFix, TaskID: id, Reason: reason, Queued: queued})
	if queued {
		k.claims().Logf("queued CI fixer for %s", id)
	} else {
		k.claims().Logf("%s: CI fixer already queued (keeper work %d)", id, wid)
	}
	return nil
}

// queueGate queues the local gate of task id, restacked to head, as keeper work and reports
// it. The new head is recorded already; RunWork gates it and re-publishes the task.
func (k *keeper) queueGate(ctx context.Context, id, head string) error {
	q, err := k.queueGateItem(ctx, id, head)
	if err != nil {
		return err
	}
	k.res.Queued = append(k.res.Queued, q)
	return nil
}

// queueGateItem queues the gate of task id at head, logs it and returns it.
func (k *keeper) queueGateItem(ctx context.Context, id, head string) (QueuedWork, error) {
	reason := gateReasonHead + head
	wid, queued, err := k.Store.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandKeeperGate, TaskID: id, Reason: reason}, k.now())
	if err != nil {
		return QueuedWork{}, fmt.Errorf("%s: queue its gate at %s: %w", id, strx.Short(head), err)
	}
	if queued {
		k.claims().Logf("queued gate for %s at %s", id, strx.Short(head))
	} else {
		k.claims().Logf("%s: gate already queued (keeper work %d)", id, wid)
	}
	return QueuedWork{ID: wid, Kind: store.CommandKeeperGate, TaskID: id, Reason: reason, Queued: queued}, nil
}

// syncQueuedGates collects the gates the sync of a pass queues (syncer.Options.QueueGate)
// while its steps run, for the pass's result once the sync returns.
type syncQueuedGates struct {
	mu     sync.Mutex
	queued []QueuedWork
}

// syncQueueGate is syncer.Options.QueueGate of the pass: with QueueWork the sync's re-gates
// are queued into into, otherwise (nil) the sync gates inline.
func (k *keeper) syncQueueGate(into *syncQueuedGates) func(ctx context.Context, t store.Task, br store.Branch) error {
	if !k.QueueWork {
		return nil
	}
	return func(ctx context.Context, t store.Task, br store.Branch) error {
		q, err := k.queueGateItem(ctx, t.ID, br.HeadSHA)
		if err != nil {
			return err
		}
		// The sync's steps may settle tasks of several goals at the same time.
		into.mu.Lock()
		defer into.mu.Unlock()
		into.queued = append(into.queued, q)
		return nil
	}
}

// queueGateFix queues the fixer of task t, whose gate g turned red after the sync restacked
// it. The gate failure is recorded under the task's claim first, as the findings the fixer
// starts from: RunWork has no gate result to record.
func (k *keeper) queueGateFix(ctx context.Context, t store.Task, g gate.Result) error {
	br, err := k.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("%s: load its branch to queue the fixer of its red gate: %w", t.ID, err)
	}
	return k.withClaim(ctx, t.ID, t.Status, func() error {
		if recorded, err := k.recordGateFailure(ctx, t.ID, g); err != nil || !recorded {
			return err
		}
		return k.queueCIFix(ctx, t.ID, ciFixReasonGate+br.HeadSHA)
	})
}

// RunWork runs the keeper work w, a store.CommandCIFix or store.CommandKeeperGate item that a
// pass with QueueWork queued and that o.Claimer has claimed (store.ClaimCommand): it runs under the claim the
// work holds, which it neither takes again nor releases. It first checks that the task still
// needs the fixer: one that landed meanwhile, whose CI is no longer red at its published head
// or whose red gate was left behind (its head moved) is left alone, and the outcome says why.
// Otherwise it runs the fix path a pass runs inline: the CI failure's send-back, restack or
// re-publish, or the gate fixer and the re-publish of a published task. Whoever runs the work
// holds an agent slot for it: TryAgent is not asked.
//
// A gate item is run as runGateWork says: the gate at the task's recorded head, the
// re-publish of a published task on green, the fixer on red.
func RunWork(ctx context.Context, o Options, w store.Command) (WorkOutcome, error) {
	steps := &stepper{fn: o.Step}
	defer steps.finish()
	o.steps = steps
	o.TryAgent = nil
	res := newResult()
	out := WorkOutcome{Result: res}
	if w.Kind != store.CommandCIFix && w.Kind != store.CommandKeeperGate {
		return out, fmt.Errorf("run keeper work %d on %s: RunWork does not run %q work; only %q and %q", w.ID, w.TaskID, w.Kind, store.CommandCIFix, store.CommandKeeperGate)
	}
	if o.Claimer.Owner == "" {
		return out, fmt.Errorf("run keeper work %d on %s: no claimer; pass the claimer that claimed the work (store.ClaimCommand)", w.ID, w.TaskID)
	}
	if w.Holder != "" && w.Holder != o.Claimer.Owner {
		return out, fmt.Errorf("run keeper work %d on %s: it is claimed by %s, not by %s; run it with the claimer that claimed it", w.ID, w.TaskID, w.Holder, o.Claimer.Owner)
	}
	if o.Pipeline == nil {
		return out, errors.New("keeper: no pipeline to run the fixer with")
	}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: &res, recheck: &mergeRecheck{}, fanInBad: map[string]bool{}}
	run, what := k.runCIFixWork, "CI fixer"
	if w.Kind == store.CommandKeeperGate {
		run, what = k.runGateWork, "gate"
	}
	ran, why, err := run(ctx, w)
	out = WorkOutcome{Ran: ran, Outcome: why, Result: res}
	if err != nil {
		return out, fmt.Errorf("keeper work %d (%s on %s): %w", w.ID, w.Kind, w.TaskID, err)
	}
	if !ran {
		k.claims().Logf("%s: queued %s not run: %s", w.TaskID, what, why)
	}
	return out, nil
}

// runCIFixWork checks that task w.TaskID still needs the ci-fix work w and runs it. It reports
// whether it ran and what it did, or why it did not.
func (k *keeper) runCIFixWork(ctx context.Context, w store.Command) (ran bool, outcome string, err error) {
	id := w.TaskID
	sha, gateRed := strings.CutPrefix(w.Reason, ciFixReasonGate)
	if !gateRed {
		var ok bool
		if sha, ok = strings.CutPrefix(w.Reason, ciFixReasonCI); !ok {
			return false, "", fmt.Errorf("reason %q names neither a CI failure (%q) nor a red gate (%q); the item was not queued by a keeper pass", w.Reason, ciFixReasonCI, ciFixReasonGate)
		}
	}
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return false, "", fmt.Errorf("load %s to run its CI fixer: %w", id, err)
	}
	if t.Status == store.TaskLanded {
		return false, "the task landed meanwhile", nil
	}
	if !gateRed && !k.Cfg.CIFix {
		return false, "ci_fix is off", nil
	}
	if landed, err := k.landedMeanwhile(ctx, id, "running its CI fixer"); err != nil {
		return false, "", err
	} else if landed {
		return false, "the task landed meanwhile", nil
	}
	if t, err = k.Store.GetTask(ctx, id); err != nil {
		return false, "", fmt.Errorf("load %s to run its CI fixer: %w", id, err)
	}
	outcome = fmt.Sprintf("the task is busy or changed meanwhile (it was %s)", t.Status)
	err = k.withClaim(ctx, id, t.Status, func() error {
		if gateRed {
			ran, outcome, err = k.runGateFixWork(ctx, t, sha)
		} else {
			ran, outcome, err = k.runCIFailureWork(ctx, t, sha)
		}
		return err
	})
	return ran, outcome, err
}

// runCIFailureWork acts on the CI failure of the claimed task t if CI is still red at its
// published head and no one acted on it yet. sha is the commit whose failure queued the work.
func (k *keeper) runCIFailureWork(ctx context.Context, t store.Task, sha string) (bool, string, error) {
	if !store.IsPublished(t.Status) {
		return false, fmt.Sprintf("the task is no longer published (it is %s)", t.Status), nil
	}
	rec, acted, err := k.actOnCIFailure(ctx, t.ID)
	if err != nil || acted {
		return acted, fmt.Sprintf("ran the CI fixer for the CI failure at %s", strx.Short(rec.SHA)), err
	}
	br, err := k.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return false, "", fmt.Errorf("task %s is published but its branch cannot be loaded: %w", t.ID, err)
	}
	switch {
	case rec.SHA != br.PublishedSHA || rec.State == "":
		return false, fmt.Sprintf("CI has not reported on the published head %s yet (the failure was at %s)", strx.Short(br.PublishedSHA), strx.Short(sha)), nil
	case rec.State != "failure":
		return false, fmt.Sprintf("CI is no longer red at the published head %s (it is %s)", strx.Short(br.PublishedSHA), rec.State), nil
	default:
		return false, fmt.Sprintf("the CI failure at %s was already acted on", strx.Short(rec.SHA)), nil
	}
}

// runGateFixWork runs the fixer of the claimed task t, whose gate went red at its head head
// after a restack, if its head is still that one.
func (k *keeper) runGateFixWork(ctx context.Context, t store.Task, head string) (bool, string, error) {
	if t.Status != store.TaskVerified && !store.IsPublished(t.Status) {
		return false, fmt.Sprintf("the task is %s, not verified or published", t.Status), nil
	}
	br, err := k.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return false, "", fmt.Errorf("%s: load its branch to run the fixer of its red gate: %w", t.ID, err)
	}
	if br.HeadSHA != head {
		return false, fmt.Sprintf("its head moved from %s, where the gate was red, to %s", strx.Short(head), strx.Short(br.HeadSHA)), nil
	}
	step := "fixer " + t.ID
	k.steps.set(step, "")
	defer k.steps.set("", "")
	fixed, err := k.fixRecorded(ctx, t, store.IsPublished(t.Status))
	if err != nil {
		return true, "", err
	}
	if fixed {
		return true, fmt.Sprintf("ran the fixer for the red gate at %s; fixed", strx.Short(head)), nil
	}
	return true, fmt.Sprintf("ran the fixer for the red gate at %s; not fixed", strx.Short(head)), nil
}

// runGateWork checks that task w.TaskID still needs the gate work w and runs it: the gate at
// its recorded head, then the re-publish of a published task when it is green, or the fixer
// when it is red, as a pass runs them inline. One that landed, whose head moved from the one
// the item names, or whose parent has keeper work queued or running (the parent is about to
// change, and its change restacks the task again) is left alone. It reports whether it ran
// and what it did, or why it did not.
func (k *keeper) runGateWork(ctx context.Context, w store.Command) (ran bool, outcome string, err error) {
	id := w.TaskID
	head, ok := strings.CutPrefix(w.Reason, gateReasonHead)
	if !ok {
		return false, "", fmt.Errorf("reason %q does not name a restacked head (%q); the item was not queued by a keeper pass", w.Reason, gateReasonHead)
	}
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return false, "", fmt.Errorf("load %s to run its gate: %w", id, err)
	}
	if t.Status == store.TaskLanded {
		return false, "the task landed meanwhile", nil
	}
	if parent, err := k.parentWithWork(ctx, id); err != nil || parent != "" {
		return false, fmt.Sprintf("its parent %s has keeper work queued or running and is about to change", parent), err
	}
	if store.IsPublished(t.Status) {
		if landed, err := k.landedMeanwhile(ctx, id, "running its gate"); err != nil {
			return false, "", err
		} else if landed {
			return false, "the task landed meanwhile", nil
		}
		if t, err = k.Store.GetTask(ctx, id); err != nil {
			return false, "", fmt.Errorf("load %s to run its gate: %w", id, err)
		}
	}
	outcome = fmt.Sprintf("the task is busy or changed meanwhile (it was %s)", t.Status)
	err = k.withClaim(ctx, id, t.Status, func() error {
		ran, outcome, err = k.gateWork(ctx, t, head)
		return err
	})
	return ran, outcome, err
}

// parentWithWork returns a dependency of task id that has keeper work queued or running, ""
// when none has.
func (k *keeper) parentWithWork(ctx context.Context, id string) (string, error) {
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of %s to check their keeper work: %w", id, err)
	}
	if len(deps) == 0 {
		return "", nil
	}
	q, err := k.Store.CommandQueue(ctx)
	if err != nil {
		return "", err
	}
	for _, d := range deps {
		for _, w := range q {
			if w.TaskID == d {
				return d, nil
			}
		}
	}
	return "", nil
}

// gateWork gates the claimed task t at its recorded head if that is still head, and
// re-publishes a published task on green or runs the fixer on red.
func (k *keeper) gateWork(ctx context.Context, t store.Task, head string) (bool, string, error) {
	if t.Status != store.TaskVerified && !store.IsPublished(t.Status) {
		return false, fmt.Sprintf("the task is %s, not verified or published", t.Status), nil
	}
	br, err := k.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return false, "", fmt.Errorf("%s: load its branch to run its gate: %w", t.ID, err)
	}
	if br.HeadSHA != head {
		return false, fmt.Sprintf("its head moved from %s, where the gate was queued, to %s", strx.Short(head), strx.Short(br.HeadSHA)), nil
	}
	wasPublished := store.IsPublished(t.Status)
	if err := k.claims().Activity(ctx, t.ID, "waiting for gate"); err != nil {
		return false, "", err
	}
	po, actErr := k.gateOptions(ctx, t.ID)
	g, err := k.gateAtHead(ctx, ctx, po, t, br)
	if *actErr != nil {
		return true, "", *actErr
	}
	var flaky *publish.FlakyGateError
	if errors.As(err, &flaky) {
		return true, fmt.Sprintf("the gate at %s was flaky; the task is held", strx.Short(head)), k.claims().Hold(ctx, t, flaky)
	}
	if err != nil {
		return true, fmt.Sprintf("the gate at %s could not run; the task is blocked", strx.Short(head)),
			k.claims().Block(ctx, t.ID, fmt.Sprintf("keeper: the gate could not be re-run after the rebase: %v", err))
	}
	if !g.Passed {
		fixed, err := k.fix(ctx, t, g, wasPublished)
		if err != nil {
			return true, "", err
		}
		if fixed {
			return true, fmt.Sprintf("the gate was red at %s; ran the fixer, fixed", strx.Short(head)), nil
		}
		return true, fmt.Sprintf("the gate was red at %s; ran the fixer, not fixed", strx.Short(head)), nil
	}
	if err := k.Store.SetBranchGate(ctx, t.ID, head); err != nil {
		return true, "", fmt.Errorf("record the gate result of %s at %s: %w", t.ID, strx.Short(head), err)
	}
	if !wasPublished {
		return true, fmt.Sprintf("the gate passed at %s", strx.Short(head)), nil
	}
	if err := k.republish(ctx, t.ID); err != nil {
		return true, "", err
	}
	return true, fmt.Sprintf("the gate passed at %s; re-published", strx.Short(head)), nil
}
