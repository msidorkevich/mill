package keeper

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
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
	wid, queued, err := k.Store.QueueKeeperWork(ctx, store.KeeperWorkCIFix, id, reason, k.now())
	if err != nil {
		return err
	}
	k.res.Queued = append(k.res.Queued, QueuedWork{ID: wid, Kind: store.KeeperWorkCIFix, TaskID: id, Reason: reason, Queued: queued})
	if queued {
		k.claims().Logf("queued CI fixer for %s", id)
	} else {
		k.claims().Logf("%s: CI fixer already queued (keeper work %d)", id, wid)
	}
	return nil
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

// RunWork runs the keeper work w, a store.KeeperWorkCIFix item that a pass with QueueWork
// queued and that o.Claimer has claimed (store.ClaimKeeperWork): it runs under the claim the
// work holds, which it neither takes again nor releases. It first checks that the task still
// needs the fixer: one that landed meanwhile, whose CI is no longer red at its published head
// or whose red gate was left behind (its head moved) is left alone, and the outcome says why.
// Otherwise it runs the fix path a pass runs inline: the CI failure's send-back, restack or
// re-publish, or the gate fixer and the re-publish of a published task. Whoever runs the work
// holds an agent slot for it: TryAgent is not asked.
func RunWork(ctx context.Context, o Options, w store.KeeperWork) (WorkOutcome, error) {
	steps := &stepper{fn: o.Step}
	defer steps.finish()
	o.steps = steps
	o.TryAgent = nil
	res := newResult()
	out := WorkOutcome{Result: res}
	if w.Kind != store.KeeperWorkCIFix {
		return out, fmt.Errorf("run keeper work %d on %s: RunWork does not run %q work; only %q", w.ID, w.TaskID, w.Kind, store.KeeperWorkCIFix)
	}
	if o.Claimer.Owner == "" {
		return out, fmt.Errorf("run keeper work %d on %s: no claimer; pass the claimer that claimed the work (store.ClaimKeeperWork)", w.ID, w.TaskID)
	}
	if w.Owner != "" && w.Owner != o.Claimer.Owner {
		return out, fmt.Errorf("run keeper work %d on %s: it is claimed by %s, not by %s; run it with the claimer that claimed it", w.ID, w.TaskID, w.Owner, o.Claimer.Owner)
	}
	if o.Pipeline == nil {
		return out, errors.New("keeper: no pipeline to run the fixer with")
	}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: &res, recheck: &mergeRecheck{}, fanInBad: map[string]bool{}}
	ran, why, err := k.runCIFixWork(ctx, w)
	out = WorkOutcome{Ran: ran, Outcome: why, Result: res}
	if err != nil {
		return out, fmt.Errorf("keeper work %d (%s on %s): %w", w.ID, w.Kind, w.TaskID, err)
	}
	if !ran {
		k.claims().Logf("%s: queued CI fixer not run: %s", w.TaskID, why)
	}
	return out, nil
}

// runCIFixWork checks that task w.TaskID still needs the ci-fix work w and runs it. It reports
// whether it ran and what it did, or why it did not.
func (k *keeper) runCIFixWork(ctx context.Context, w store.KeeperWork) (ran bool, outcome string, err error) {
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
