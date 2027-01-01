package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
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
// gate command a pass queues for a restacked task.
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

// gateCmdPriority is the priority of the gate commands the keeper queues: they get a freed
// gate slot before the task gates of the pipeline.
const gateCmdPriority = 1

// queueGate queues the local gate of task id, restacked to head, as a gate command and reports
// it. The new head is recorded already; a later pass acts on the ended command (endedGates).
func (k *keeper) queueGate(ctx context.Context, id, head string) error {
	q, err := k.queueGateItem(ctx, id, head)
	if err != nil {
		return err
	}
	k.res.Queued = append(k.res.Queued, q)
	return nil
}

// regateInput is the gate command input of the re-gate of task t at head: its check commands
// in a throwaway worktree at head.
func (k *keeper) regateInput(t store.Task, head string) gatecmd.Input {
	return gatecmd.Input{
		Commit: head, TaskID: t.ID, Root: k.Paths.Root,
		Cmds:        strx.NonEmpty(append([]string{k.Cfg.CheckCmd}, t.Checks...)),
		Fingerprint: store.GateFingerprint(k.Cfg.CheckCmd, t.Checks, k.Cfg.GateEnv, k.Cfg.TestReports),
		Label:       t.ID + " keeper gate",
	}
}

// queueGateItem queues the gate of task id at head as a gate command of priority
// gateCmdPriority, logs it and returns it.
func (k *keeper) queueGateItem(ctx context.Context, id, head string) (QueuedWork, error) {
	reason := gateReasonHead + head
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return QueuedWork{}, fmt.Errorf("%s: load it to queue its gate at %s: %w", id, strx.Short(head), err)
	}
	active, err := k.activeGate(ctx, id, head)
	if err != nil {
		return QueuedWork{}, err
	}
	if active.ID != 0 {
		k.claims().Logf("%s: gate already queued (gate command %d)", id, active.ID)
		return QueuedWork{ID: active.ID, Kind: store.CommandGate, TaskID: id, Reason: active.Reason}, nil
	}
	wid, err := gatecmd.Queue(ctx, k.Store, k.regateInput(t, head), gateCmdPriority, reason, k.now())
	if err != nil {
		return QueuedWork{}, fmt.Errorf("%s: queue its gate at %s: %w", id, strx.Short(head), err)
	}
	k.claims().Logf("queued gate for %s at %s (gate command %d)", id, strx.Short(head), wid)
	return QueuedWork{ID: wid, Kind: store.CommandGate, TaskID: id, Reason: reason, Queued: true}, nil
}

// activeGate returns the gate command of task id at head that is queued or running; its ID is
// 0 when there is none.
func (k *keeper) activeGate(ctx context.Context, id, head string) (store.Command, error) {
	q, err := k.Store.CommandQueue(ctx)
	if err != nil {
		return store.Command{}, fmt.Errorf("%s: read the command queue to find its gate at %s: %w", id, strx.Short(head), err)
	}
	for _, c := range q {
		if c.Kind == store.CommandGate && c.TaskID == id && gateCommit(c) == head {
			return c, nil
		}
	}
	return store.Command{}, nil
}

// regateAtHead reports whether a pass with QueueWork leaves task id at head to endedGates: a
// gate command at head is queued or running, or head has not passed a gate yet (gate is the
// last head that did) and the latest gate command that ended is a keeper re-gate (priority
// gateCmdPriority) at head. Once head is gated, an ended command no longer matters: endedGates
// does nothing for one that was skipped, say, so waiting for it would never end. With
// restack_gate = "local", a head that moved past its last gate is left to endedGates too: its
// re-gate may not be queued yet (a sync queues it in a deferred step, a keeper restack once
// its parent settles), and endedGates queues it.
func (k *keeper) regateAtHead(ctx context.Context, id, head, gate string) (bool, error) {
	if !k.QueueWork || head == "" {
		return false, nil
	}
	if gate != "" && gate != head && !k.Cfg.RestackGateCI() {
		return true, nil
	}
	active, err := k.activeGate(ctx, id, head)
	if err != nil {
		return false, err
	}
	if active.ID != 0 {
		return true, nil
	}
	if gate == head {
		return false, nil
	}
	last, ok, err := k.Store.LatestFinishedCommand(ctx, store.CommandGate, id)
	if err != nil {
		return false, err
	}
	return ok && last.Priority >= gateCmdPriority && gateCommit(last) == head, nil
}

// gateCommit is the commit the gate command c gates, "" when its input names none.
func gateCommit(c store.Command) string {
	var in gatecmd.Input
	if json.Unmarshal(c.Input, &in) != nil {
		return ""
	}
	return in.Commit
}

// endedGates acts on the re-gates the keeper queued as gate commands (QueueWork), for each
// verified or published task whose head has not passed a gate: the ended gate command at
// its head re-publishes a published task when done, or records the gate failure and queues the
// ci-fix fixer when failed (queueGateFix). A re-gate skipped at the head is queued again,
// whatever restack_gate says; with restack_gate = "local", a head that never had one is
// queued too.
// A task whose parent is about to change is left for its parent's work.
func (k *keeper) endedGates(ctx context.Context) error {
	goals, err := k.Store.ListGoals(ctx)
	if err != nil {
		return fmt.Errorf("list the goals to act on their ended gate commands: %w", err)
	}
	for _, gl := range goals {
		tasks, err := k.Store.GoalTasks(ctx, gl.ID)
		if err != nil {
			return fmt.Errorf("list the tasks of %s to act on their ended gate commands: %w", gl.ID, err)
		}
		for _, t := range tasks {
			if t.Status != store.TaskVerified && !store.IsPublished(t.Status) {
				continue
			}
			if err := k.endedGate(ctx, t); err != nil {
				return err
			}
		}
	}
	return nil
}

// endedGate is endedGates for the task t.
func (k *keeper) endedGate(ctx context.Context, t store.Task) error {
	br, err := k.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("%s: load its branch to act on its gate command: %w", t.ID, err)
	}
	head := br.HeadSHA
	if head == "" || br.GateSHA == "" {
		return nil
	}
	if br.GateSHA == head {
		return k.republishGated(ctx, t, br)
	}
	if active, err := k.activeGate(ctx, t.ID, head); err != nil || active.ID != 0 {
		return err
	}
	if fin, ok, err := k.Store.LatestFinishedCommand(ctx, store.CommandGate, t.ID); err != nil {
		return err
	} else if ok && fin.State == store.CommandSkipped && fin.Priority >= gateCmdPriority && gateCommit(fin) == head {
		// The re-gate queued at the head (a local restack gate or a sync re-gate, whatever
		// restack_gate says) was skipped: it is still needed.
		if parent, _, err := k.parentPending(ctx, t.ID, false); err != nil || parent != "" {
			return err
		}
		return k.queueGate(ctx, t.ID, head)
	}
	last, ok, err := k.Store.LatestEndedCommand(ctx, store.CommandGate, t.ID)
	if err != nil {
		return err
	}
	if !ok || last.Priority < gateCmdPriority || gateCommit(last) != head {
		// No re-gate ended at the head. A keeper restack with restack_gate = "ci" defers to CI
		// on purpose; with "local", one that was never queued is queued now.
		if k.Cfg.RestackGateCI() {
			return nil
		}
		if parent, _, err := k.parentPending(ctx, t.ID, false); err != nil || parent != "" {
			return err
		}
		return k.queueGate(ctx, t.ID, head)
	}
	if parent, err := k.parentWithWork(ctx, t.ID); err != nil || parent != "" {
		return err
	}
	if last.State == store.CommandFailed {
		return k.failedGate(ctx, t, last, head)
	}
	return k.passedGate(ctx, t, last, head)
}

// republishGated re-publishes the published task t whose re-gate passed at its head and
// recorded its gate there (a gate command records the pass it ran), but whose review still
// shows an older tree: the latest ended gate command at the head is a keeper re-gate, done.
func (k *keeper) republishGated(ctx context.Context, t store.Task, br store.Branch) error {
	head := br.HeadSHA
	if !store.IsPublished(t.Status) || br.PublishedSHA == "" {
		return nil
	}
	last, ok, err := k.Store.LatestEndedCommand(ctx, store.CommandGate, t.ID)
	if err != nil {
		return err
	}
	if !ok || last.State != store.CommandDone || last.Priority < gateCmdPriority || gateCommit(last) != head {
		return nil
	}
	// The published commit squashes the head: the same tree means the head is published.
	pubTree, err := gitx.TreeOf(ctx, k.Paths.Root, br.PublishedSHA)
	if err != nil {
		return fmt.Errorf("%s: read the tree of its published commit %s to check that its head is published: %w; fetch the review branch and retry", t.ID, strx.Short(br.PublishedSHA), err)
	}
	headTree, err := gitx.TreeOf(ctx, k.Paths.Root, head)
	if err != nil {
		return fmt.Errorf("%s: read the tree of its head %s to check that it is published: %w", t.ID, strx.Short(head), err)
	}
	if pubTree == headTree {
		return nil
	}
	if parent, err := k.parentWithWork(ctx, t.ID); err != nil || parent != "" {
		return err
	}
	return k.passedGate(ctx, t, last, head)
}

// passedGate records the gate command c, done at head, as the gate of task t and re-publishes
// t when it is published, as the gate run inline does.
func (k *keeper) passedGate(ctx context.Context, t store.Task, c store.Command, head string) error {
	if store.IsPublished(t.Status) {
		if landed, err := k.landedMeanwhile(ctx, t.ID, "re-publishing it after its gate"); err != nil || landed {
			return err
		}
		var err error
		if t, err = k.Store.GetTask(ctx, t.ID); err != nil {
			return fmt.Errorf("load %s to re-publish it after its gate: %w", t.ID, err)
		}
	}
	return k.withClaim(ctx, t.ID, t.Status, func() error {
		br, err := k.Store.GetBranch(ctx, t.ID)
		if err != nil {
			return fmt.Errorf("%s: load its branch to record its gate: %w", t.ID, err)
		}
		if br.HeadSHA != head {
			return nil
		}
		if err := k.Store.SetBranchGate(ctx, t.ID, head); err != nil {
			return fmt.Errorf("record the gate result of %s at %s: %w", t.ID, strx.Short(head), err)
		}
		k.claims().Logf("%s: gate passed at %s (gate command %d)", t.ID, strx.Short(head), c.ID)
		if !store.IsPublished(t.Status) {
			return nil
		}
		return k.republish(ctx, t.ID)
	})
}

// failedGate records the red gate of the gate command c, failed at head, and queues the
// fixer of task t (queueGateFix), unless the fixer of that red gate was queued already.
func (k *keeper) failedGate(ctx context.Context, t store.Task, c store.Command, head string) error {
	reason := ciFixReasonGate + head
	q, err := k.Store.CommandQueue(ctx)
	if err != nil {
		return fmt.Errorf("%s: read the command queue to queue the fixer of its red gate: %w", t.ID, err)
	}
	for _, w := range q {
		if w.Kind == store.CommandCIFix && w.TaskID == t.ID {
			return nil
		}
	}
	if fix, ok, err := k.Store.LatestEndedCommand(ctx, store.CommandCIFix, t.ID); err != nil || (ok && fix.Reason == reason) {
		return err
	}
	g, _, _, err := gatecmd.Result(ctx, k.Store, c.ID)
	if err != nil {
		// The gate could not run (no gate host, say) or left no readable result: there is no
		// red gate to fix. The gate is queued again; the pass goes on.
		k.claims().Logf("%s: gate command %d at %s failed without a gate result (%q); queuing the gate again", t.ID, c.ID, strx.Short(head), c.Outcome)
		if parent, _, err := k.parentPending(ctx, t.ID, false); err != nil || parent != "" {
			return err
		}
		return k.queueGate(ctx, t.ID, head)
	}
	k.claims().Logf("%s: gate red at %s (gate command %d)", t.ID, strx.Short(head), c.ID)
	return k.queueGateFix(ctx, t, g)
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

// RunWork runs the keeper work w, a store.CommandCIFix item that a
// pass with QueueWork queued and that o.Claimer has claimed (store.ClaimCommand): it runs under the claim the
// work holds, which it neither takes again nor releases. It first checks that the task still
// needs the fixer: one that landed meanwhile, whose CI is no longer red at its published head
// or whose red gate was left behind (its head moved) is left alone, and the outcome says why.
// Otherwise it runs the fix path a pass runs inline: the CI failure's send-back, restack or
// re-publish, or the gate fixer and the re-publish of a published task. Whoever runs the work
// holds an agent slot for it: TryAgent is not asked.
func RunWork(ctx context.Context, o Options, w store.Command) (WorkOutcome, error) {
	steps := &stepper{fn: o.Step}
	defer steps.finish()
	o.steps = steps
	o.TryAgent = nil
	res := newResult()
	out := WorkOutcome{Result: res}
	if w.Kind != store.CommandCIFix {
		return out, fmt.Errorf("run keeper work %d on %s: RunWork does not run %q work; only %q", w.ID, w.TaskID, w.Kind, store.CommandCIFix)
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
