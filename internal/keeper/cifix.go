package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// CIFixStartedEvent records that the keeper sent a task back to its implementer for a CI
// failure, in the same transaction as the send-back; its seq is the ci-status event acted on,
// so each failure record is sent back once.
const CIFixStartedEvent = "ci-fix-started"

// CIStaleBaseEvent records that a CI failure ran on a base behind the task's restack target:
// the keeper restacked and re-published the task instead of sending it back. Its seq is the
// ci-status event acted on.
const CIStaleBaseEvent = "ci-stale-base"

// CIFixNothingEvent is the event of older versions, whose CI fixer ran in the keeper: it
// committed nothing for a CI failure and the task stayed published. Nothing writes it any more;
// databases that hold it are still read. Its seq is the ci-status event acted on.
const CIFixNothingEvent = "ci-fix-nothing"

// CIRepublishedEvent records that a CI failure ran on a published commit whose tree differs
// from the tree Publish would build now from the task's gated head: the keeper re-published
// the task instead of sending it back. Its seq is the ci-status event acted on.
const CIRepublishedEvent = "ci-republished"

// fixCI acts on every published task whose latest CI status is a failure of its current
// published head that no earlier pass acted on: it restacks or re-publishes the task when the
// failure may not be the task's, and sends it back to its implementer otherwise (KP7). It does
// nothing unless ci_fix is set. A failure of an older head is ignored: the next poll queries
// the current one. A task the pass's poll failed for is left to a later pass. A send-back runs
// no agent and needs no agent slot; a restack of a stale base, whose resolver or gate fixer may
// run, takes one first. With QueueWork it queues a ci-fix item for the task instead, which
// RunWork runs.
func (k *keeper) fixCI(ctx context.Context) error {
	if !k.Cfg.CIFix {
		return nil
	}
	tasks, err := k.Store.PublishedSummaries(ctx)
	if err != nil {
		return fmt.Errorf("list the published tasks to act on their CI failures: %w", err)
	}
	for _, ts := range tasks {
		if g, _ := store.SplitTaskID(ts.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if len(k.Tasks) > 0 && !slices.Contains(k.Tasks, ts.ID) {
			continue
		}
		if slices.Contains(k.pollFailed, ts.ID) {
			continue
		}
		rec, due, err := k.ciFailure(ctx, ts.ID)
		if err != nil {
			return err
		}
		if due == ciNotDue {
			continue
		}
		// A task merged since the pass's sync is landed, not sent back.
		if landed, err := k.landedMeanwhile(ctx, ts.ID, "acting on its CI failure"); err != nil {
			return err
		} else if landed {
			continue
		}
		if k.QueueWork {
			if err := k.claims().WithClaim(ctx, ts.ID, ts.Status, func() error {
				// CI may have passed since the failure was recorded: then nothing is queued.
				if passed, err := k.ciPassedSince(ctx, ts.ID, rec); err != nil || passed {
					return err
				}
				// A failure the change cannot reach, or only in known flaky tests, is re-run once first.
				if asked, err := k.ciRerunBeforeFix(ctx, ts.ID, rec); err != nil || asked {
					return err
				}
				return k.queueCIFix(ctx, ts.ID, ciFixReasonCI+rec.SHA)
			}); err != nil {
				return err
			}
			continue
		}
		if err := k.claims().WithClaim(ctx, ts.ID, ts.Status, func() error {
			_, _, err := k.actOnCIFailure(ctx, ts.ID)
			return err
		}); err != nil {
			return err
		}
	}
	return nil
}

// actOnCIFailure reads the CI failure of the claimed published task id again, as another
// process may have acted on it meanwhile, and acts on it if it is still due. It returns the
// record read and whether it acted.
func (k *keeper) actOnCIFailure(ctx context.Context, id string) (cistatus.Record, bool, error) {
	rec, due, err := k.ciFailure(ctx, id)
	if err != nil || due == ciNotDue {
		return rec, false, err
	}
	// CI may have passed since the failure was recorded: then nothing is done.
	if passed, err := k.ciPassedSince(ctx, id, rec); err != nil || passed {
		return rec, false, err
	}
	if due == ciDueBaseMoved {
		_, err := k.ciStaleBase(ctx, id, rec, true)
		return rec, true, err
	}
	// A failure the change cannot reach, or only in known flaky tests, is re-run once first.
	if asked, err := k.ciRerunBeforeFix(ctx, id, rec); err != nil || asked {
		return rec, asked, err
	}
	k.steps.set("CI fixer "+id, "")
	defer k.steps.set("", "")
	return rec, true, k.ciFix(ctx, id, rec)
}

// ciPassedSince runs the status hook for the published commit of the claimed task id again
// before a CI fix of the failure rec starts, and records what it reports. It reports whether
// CI is no longer failing there (success or pending): then no fix is needed, and it says so.
// A hook that fails or prints no status cannot tell, so the fix goes ahead as before.
func (k *keeper) ciPassedSince(ctx context.Context, id string, rec cistatus.Record) (bool, error) {
	st, sha, ok, err := k.ciReadNow(ctx, id)
	if err != nil || !ok || sha != rec.SHA || st.State == "failure" {
		return false, err
	}
	k.claims().Logf("%s: CI passed since; no fix needed", id)
	return true, nil
}

// ciReadNow runs the status hook for the published commit of the claimed published task id
// and records the status it reports when it changed (cistatus.RecordIfChanged), which makes the
// task ci-green or ci-red on a final state. It returns the status and the commit it is of; ok
// is false when no status hook is configured, or the hook failed or printed no status.
func (k *keeper) ciReadNow(ctx context.Context, id string) (st hook.Status, sha string, ok bool, err error) {
	if k.Cfg.Status == "" {
		return st, "", false, nil
	}
	doc, err := hook.Build(ctx, k.Store, k.Cfg, k.Paths.Root, id, hook.EventStatus, "")
	if err != nil {
		return st, "", false, fmt.Errorf("query the CI status of %s again: %w", id, err)
	}
	goalID, _ := store.SplitTaskID(id)
	r := hook.Runner{Store: k.Store, Cfg: k.Cfg, Root: k.Paths.Root, Stderr: k.Stderr, Now: k.Now}
	res, err := r.Run(ctx, hook.EventStatus, goalID, id, doc)
	if err != nil {
		return st, "", false, fmt.Errorf("query the CI status of %s again: %w", id, err)
	}
	if res.Skipped || res.Failed() || res.Status == nil {
		return st, "", false, nil
	}
	if _, err := cistatus.RecordIfChanged(ctx, k.Store, id, doc.HeadSHA, *res.Status); err != nil {
		return st, "", false, err
	}
	return *res.Status, doc.HeadSHA, true, nil
}

// ciDue says what a pass does about the latest CI record of a published task.
type ciDue int

const (
	// ciNotDue: nothing to do.
	ciNotDue ciDue = iota
	// ciDueFix: a failure no pass acted on; ciFix handles it (stale base, tree, send-back).
	ciDueFix
	// ciDueBaseMoved: a failure already acted on whose restack target moved since; only
	// ciStaleBase handles it, never a send-back.
	ciDueBaseMoved
)

// ciFailure returns the latest ci-status record of task id and what is due for it. Only a
// failure of the task's current published head is due: for ciFix when no ci-fix-started,
// ci-stale-base or ci-republished event names it, otherwise for a restack when the task's
// restack target tip is not in the failing commit and no ci-stale-base event records that tip
// for it.
func (k *keeper) ciFailure(ctx context.Context, id string) (cistatus.Record, ciDue, error) {
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return cistatus.Record{}, ciNotDue, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	rec, found, err := cistatus.Latest(ctx, k.Store, id)
	if err != nil {
		return cistatus.Record{}, ciNotDue, err
	}
	if !found || rec.State != "failure" || br.PublishedSHA == "" || rec.SHA != br.PublishedSHA {
		return rec, ciNotDue, nil
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return rec, ciNotDue, fmt.Errorf("read the events of %s to see whether its CI failure was acted on: %w", id, err)
	}
	handled := false
	var targets []string // the targets of the ci-stale-base events of rec
	for _, e := range evs {
		if e.Kind != CIFixStartedEvent && e.Kind != CIStaleBaseEvent && e.Kind != CIRepublishedEvent {
			continue
		}
		var d struct {
			Seq    int64  `json:"seq"`
			Target string `json:"target"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return rec, ciNotDue, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if d.Seq != rec.Seq {
			continue
		}
		handled = true
		if e.Kind == CIStaleBaseEvent {
			targets = append(targets, d.Target)
		}
	}
	if !handled {
		return rec, ciDueFix, nil
	}
	tg, err := k.ciRestackTarget(ctx, id)
	switch {
	case err != nil:
		var pe *fanInPlanError
		if errors.As(err, &pe) {
			// Whether the base moved cannot be told: ciStaleBase reports it.
			return rec, ciDueBaseMoved, nil
		}
		return rec, ciNotDue, err
	case tg.wait || slices.Contains(targets, tg.tip):
		return rec, ciNotDue, nil
	}
	in, err := gitx.IsAncestor(ctx, k.Paths.Root, tg.tip, ciTested(tg, br, rec.SHA))
	if err != nil {
		return rec, ciNotDue, fmt.Errorf("compare the CI run of %s at %s with %s: %w", id, strx.Short(rec.SHA), tg.onto, err)
	}
	if in {
		return rec, ciNotDue, nil
	}
	return rec, ciDueBaseMoved, nil
}

// ciFix acts on the CI failure rec of the claimed published task id: a failure on a stale base
// or an outdated published tree restacks or re-publishes the task, any other sends it back to
// its implementer with the failing checks as findings. The ci-fix-started event that marks rec
// as acted on is recorded in the transaction of the send-back.
func (k *keeper) ciFix(ctx context.Context, id string, rec cistatus.Record) error {
	if stale, err := k.ciStaleBase(ctx, id, rec, false); err != nil || stale {
		return err
	}
	if differs, err := k.ciTreeDiffers(ctx, id, rec); err != nil || differs {
		return err
	}
	findings, names := ciFailureFindings(rec)
	res, err := sendback.Send(ctx, sendback.Options{Store: k.Store, TaskID: id, Findings: findings,
		Reason:  fmt.Sprintf("CI failed at %s: %s", strx.Short(rec.SHA), names),
		Claimer: &k.Claimer, Origin: store.OpOriginAuto, Command: "keep", Out: k.Stderr,
		EventKind: CIFixStartedEvent, EventData: map[string]any{"seq": rec.Seq, "sha": rec.SHA}})
	if res.Sent {
		k.claims().Logf("%s: CI failed at %s (%s); sent back to the implementer", id, strx.Short(rec.SHA), names)
	}
	if err != nil {
		return fmt.Errorf("send %s back for its CI failure at %s: %w", id, strx.Short(rec.SHA), err)
	}
	if res.ReopenedGoal != "" {
		k.claims().Logf("%s: goal %s was %s; reopened (approved)", id, res.ReopenedGoal, res.GoalWas)
	}
	return nil
}

// ciFailureFindings returns the findings the CI failure rec sends a task back with, one per
// failing check, and the names of those checks for the reason. A failure that names no failing
// check gives one finding that says so.
func ciFailureFindings(rec cistatus.Record) (findings []prompt.Finding, names string) {
	failing := cistatus.FailingChecks(rec)
	if len(failing) == 0 {
		issue := fmt.Sprintf("CI failed at the published commit %s, but the status hook reported no failing check", rec.SHA)
		if rec.URL != "" {
			issue += "; read the CI results at " + rec.URL
		} else {
			issue += " and no CI URL"
		}
		return []prompt.Finding{{Source: "ci", Issue: issue + ".", Commit: rec.SHA}}, "no failing check reported"
	}
	list := make([]string, len(failing))
	checks := make([]pipeline.CICheck, len(failing))
	for i, c := range failing {
		list[i] = c.Name
		checks[i] = pipeline.CICheck{Name: c.Name, State: c.State, URL: c.URL, Summary: c.Summary, Log: c.Log}
	}
	// The implementer works on the task branch, not on the published squash: tell it which
	// commit CI tested, so a failure it cannot reproduce at its head is not taken as nothing to
	// fix.
	note := fmt.Sprintf("CI tested the published commit %s (this task's own change squashed onto its parent); its tree is the one the task's gated head publishes to now, so the local head differs from it only by the parent.", rec.SHA)
	if s := strings.TrimSpace(checks[0].Summary); s != "" {
		note += "\n" + s
	}
	checks[0].Summary = note
	return pipeline.CIFindings(rec.SHA, checks), strings.Join(list, ", ")
}

// ciTreeDiffers re-publishes the claimed published task id instead of sending it back for the
// CI failure rec when the tree of the commit CI tested differs from the tree Publish would build
// now from the task's gated head: the published commit was built on a parent that lacked
// something, or the parent moved, so the failure may not be the task's. A publish refusal (such
// as a parent lacking a landed dependency) is reported by the re-publish, never turned into a
// send-back. It reports whether it re-published; the next poll queries CI at the new head.
func (k *keeper) ciTreeDiffers(ctx context.Context, id string, rec cistatus.Record) (bool, error) {
	root := k.Paths.Root
	tested, err := gitx.TreeOf(ctx, root, rec.SHA)
	if err != nil {
		return false, fmt.Errorf("read the tree of %s, the commit CI tested for %s; fetch it and retry: %w", strx.Short(rec.SHA), id, err)
	}
	reason := ""
	now, err := publish.PublishTree(ctx, k.claims().PublishOptions(id))
	var re *publish.RefusedError
	switch {
	case errors.As(err, &re):
		reason = "publishing it now is refused: " + err.Error()
	case err != nil:
		return false, fmt.Errorf("build the tree %s would publish now, to compare it with %s that CI tested: %w", id, strx.Short(rec.SHA), err)
	case now != tested:
		reason = fmt.Sprintf("its tree differs from the one its gated head publishes to now (%s)", strx.Short(now))
	default:
		return false, nil
	}

	goalID, _ := store.SplitTaskID(id)
	if _, err := k.Store.AppendEvent(ctx, CIRepublishedEvent, goalID, id, map[string]any{"seq": rec.Seq, "sha": rec.SHA, "tested_tree": tested, "tree": now}); err != nil {
		return true, fmt.Errorf("record that the CI failure of %s ran on an outdated published tree: %w", id, err)
	}
	k.claims().Logf("%s: CI failed at %s, but %s; re-publishing and waiting for the new CI result", id, strx.Short(rec.SHA), reason)
	return true, k.republish(ctx, id)
}

// fanInPlanError is a fan-in task's restack target that fanin.Plan could not tell.
type fanInPlanError struct{ err error }

func (e *fanInPlanError) Error() string { return e.err.Error() }
func (e *fanInPlanError) Unwrap() error { return e.err }

// ciTarget is the restack target of a published task.
type ciTarget struct {
	tg            fanin.Target // the fan-in plan, for a task with several dependencies
	onto, tip     string
	landed, fanIn bool
	wait          bool // a fan-in that must wait: there is no target yet
	// stacked: the target is the parent's head. The published commit of a stacked task sits on
	// the parent's published squash, never on that head, so the head is compared with the
	// task's own head, the one it published.
	stacked bool
}

// ciTested is the commit to look for the restack target c in when CI tested the published
// commit sha of a task whose branch is br.
func ciTested(c ciTarget, br store.Branch, sha string) string {
	if c.stacked && sha == br.PublishedSHA {
		return br.HeadSHA
	}
	return sha
}

// ciRestackTarget is the restack target of the published task id: the remote base tip when its
// dependencies landed or it has none, its parent's head for a stacked task, the fan-in plan's
// base for several dependencies. A fanin.Plan failure is a *fanInPlanError.
func (k *keeper) ciRestackTarget(ctx context.Context, id string) (ciTarget, error) {
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return ciTarget{}, fmt.Errorf("load %s to compare its CI failure with its base: %w", id, err)
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return ciTarget{}, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return ciTarget{}, fmt.Errorf("read the dependencies of %s to find its restack target: %w", id, err)
	}
	root := k.Paths.Root
	var c ciTarget
	switch {
	case len(deps) > 1:
		if c.tg, err = fanin.Plan(ctx, k.Store, k.Cfg, root, t); err != nil {
			return ciTarget{}, &fanInPlanError{err}
		}
		if c.tg.Wait != "" {
			return ciTarget{wait: true}, nil
		}
		c.onto, c.tip, c.fanIn = c.tg.Onto, c.tg.BaseSHA, true
	case len(deps) == 1:
		dt, err := k.Store.GetTask(ctx, deps[0])
		if err != nil {
			return ciTarget{}, err
		}
		db, err := k.Store.GetBranch(ctx, deps[0])
		if err != nil {
			return ciTarget{}, fmt.Errorf("dependency %s of %s has no branch: %w", deps[0], id, err)
		}
		switch {
		case dt.Status == store.TaskLanded:
			c.landed = br.Base == db.Name
		case store.Done(dt.Status) && db.HeadSHA != "":
			c.onto, c.tip, c.stacked = db.Name, db.HeadSHA, true
		default:
			return ciTarget{wait: true}, nil
		}
	}
	if c.tip == "" {
		c.onto = k.upstream
		if c.tip, err = gitx.RevParse(ctx, root, "refs/remotes/"+k.upstream); err != nil {
			return ciTarget{}, &gitx.MissingRemoteBranchError{Remote: k.Cfg.Remote, Branch: k.Cfg.BaseBranch, Err: err}
		}
	}
	return c, nil
}

// ciStaleBase restacks the claimed published task id instead of sending it back for the CI
// failure rec when the failing run's base is behind the task's restack target (the remote base
// tip when its dependencies landed or it has none, otherwise its parent's head): the failure may
// come from the old base. moved says the failure was already acted on and the target moved
// since. It reports whether the failure is of a stale base: the task was restacked, and the next
// poll queries CI at the new head, or no agent slot was free and a later pass restacks it.
func (k *keeper) ciStaleBase(ctx context.Context, id string, rec cistatus.Record, moved bool) (bool, error) {
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load %s to compare its CI failure with its base: %w", id, err)
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return false, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", id, err)
	}
	c, err := k.ciRestackTarget(ctx, id)
	if pe := (*fanInPlanError)(nil); errors.As(err, &pe) {
		// Whether the base is stale cannot be told: neither restacked nor sent back.
		return true, k.keepGoingFanIn(ctx, id, pe.err)
	}
	if err != nil || c.wait {
		return false, err
	}
	root := k.Paths.Root
	tg, onto, tip, landed, fanIn := c.tg, c.onto, c.tip, c.landed, c.fanIn
	in, err := gitx.IsAncestor(ctx, root, tip, ciTested(c, br, rec.SHA))
	if err != nil {
		return false, fmt.Errorf("compare the CI run of %s at %s with %s: %w", id, strx.Short(rec.SHA), onto, err)
	}
	if in {
		return false, nil
	}

	// The restack may need the resolver or the gate fixer. One agent slot for both is taken
	// before anything is recorded or moved: without one the task stays as it is and the failure
	// stays due, so the next pass tries again.
	release, ok := k.agentSlot(id)
	if !ok {
		return true, nil
	}
	defer release()
	try := k.TryAgent
	k.TryAgent = nil // the restack's agents run in the slot held here
	defer func() { k.TryAgent = try }()

	goalID, _ := store.SplitTaskID(id)
	if _, err := k.Store.AppendEvent(ctx, CIStaleBaseEvent, goalID, id, map[string]any{"seq": rec.Seq, "sha": rec.SHA, "target": tip}); err != nil {
		return true, fmt.Errorf("record that the CI failure of %s ran on a stale base: %w", id, err)
	}
	if moved {
		k.claims().Logf("%s: CI failed at %s and the base moved since (%s); restacking and waiting for the new CI result", id, strx.Short(rec.SHA), strx.Short(tip))
	} else {
		k.claims().Logf("%s: CI failed at %s on a stale base; restacking onto %s and waiting for the new CI result", id, strx.Short(rec.SHA), strx.Short(tip))
	}
	if fanIn {
		err = k.restack(ctx, t, br, tg)
	} else {
		err = k.rebase(ctx, t, br, onto, tip, landed)
	}
	if err != nil {
		return true, err
	}
	// The restack re-publishes a head it gated; a branch that already held the target (only
	// its review lagged) is re-published here.
	published := br.PublishedSHA
	if t, err = k.Store.GetTask(ctx, id); err != nil {
		return true, err
	}
	if br, err = k.Store.GetBranch(ctx, id); err != nil {
		return true, fmt.Errorf("task %s was restacked but its branch cannot be loaded: %w", id, err)
	}
	if !store.IsPublished(t.Status) || br.PublishedSHA != published {
		return true, nil
	}
	return true, k.republish(ctx, id)
}
