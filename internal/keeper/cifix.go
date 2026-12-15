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
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// CIFixStartedEvent records that the keeper started the fixer for a CI failure; its seq is the
// ci-status event acted on, so each failure record is fixed once.
const CIFixStartedEvent = "ci-fix-started"

// CIStaleBaseEvent records that a CI failure ran on a base behind the task's restack target:
// the keeper restacked and re-published the task instead of running the fixer. Its seq is the
// ci-status event acted on.
const CIStaleBaseEvent = "ci-stale-base"

// CIFixNothingEvent records that the fixer committed nothing for a CI failure: the task stays
// published. Its seq is the ci-status event acted on.
const CIFixNothingEvent = "ci-fix-nothing"

// CIRepublishedEvent records that a CI failure ran on a published commit whose tree differs
// from the tree Publish would build now from the task's gated head: the keeper re-published
// the task instead of running the fixer. Its seq is the ci-status event acted on.
const CIRepublishedEvent = "ci-republished"

// fixCI runs the fixer (KP7) for every published task whose latest CI status is a failure of
// its current published head that no earlier pass acted on. It does nothing unless ci_fix is
// set. A failure of an older head is ignored: the next poll queries the current one. A task
// the pass's poll failed for is left to a later pass.
func (k *keeper) fixCI(ctx context.Context) error {
	if !k.Cfg.CIFix {
		return nil
	}
	tasks, err := k.Store.TaskSummaries(ctx, store.TaskPublished)
	if err != nil {
		return fmt.Errorf("list the published tasks to fix their CI failures: %w", err)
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
		_, due, err := k.ciFailure(ctx, ts.ID)
		if err != nil {
			return err
		}
		if due == ciNotDue {
			continue
		}
		// A task merged since the pass's sync is landed, not fixed.
		if landed, err := k.landedMeanwhile(ctx, ts.ID, "running the CI fixer"); err != nil {
			return err
		} else if landed {
			continue
		}
		release, ok := k.agentSlot(ts.ID)
		if !ok {
			continue
		}
		if err := func() error {
			defer release()
			return k.claims().WithClaim(ctx, ts.ID, store.TaskPublished, func() error {
				// Read again under the claim: another process may have acted on it meanwhile.
				rec, due, err := k.ciFailure(ctx, ts.ID)
				if err != nil || due == ciNotDue {
					return err
				}
				if due == ciDueBaseMoved {
					_, err := k.ciStaleBase(ctx, ts.ID, rec, true)
					return err
				}
				return k.ciFix(ctx, ts.ID, rec)
			})
		}(); err != nil {
			return err
		}
	}
	return nil
}

// ciDue says what a pass does about the latest CI record of a published task.
type ciDue int

const (
	// ciNotDue: nothing to do.
	ciNotDue ciDue = iota
	// ciDueFix: a failure no pass acted on; ciFix handles it (stale base, tree, fixer).
	ciDueFix
	// ciDueBaseMoved: a failure already acted on whose restack target moved since; only
	// ciStaleBase handles it, never the fixer.
	ciDueBaseMoved
)

// ciFailure returns the latest ci-status record of task id and what is due for it. Only a
// failure of the task's current published head is due: for the fixer when no ci-fix-started,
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

// ciFix runs the fixer on the claimed published task id for the CI failure rec: the failing
// checks become the findings of an implement attempt; once verified (the pipeline's gate at
// the new head and its verifier passed) the task is re-published, so the next poll queries CI
// at the new head. A task the fixer does not get verified is blocked. A fixer that committed
// nothing leaves the task published, whatever the outcome.
func (k *keeper) ciFix(ctx context.Context, id string, rec cistatus.Record) error {
	if stale, err := k.ciStaleBase(ctx, id, rec, false); err != nil || stale {
		return err
	}
	if differs, err := k.ciTreeDiffers(ctx, id, rec); err != nil || differs {
		return err
	}
	failing := cistatus.FailingChecks(rec)
	names := make([]string, len(failing))
	checks := make([]pipeline.CICheck, len(failing))
	for i, c := range failing {
		names[i] = c.Name
		checks[i] = pipeline.CICheck(c)
	}
	// The fixer works on the task branch, not on the published squash: tell it which commit
	// CI tested, so a failure it cannot reproduce at its head is not taken as nothing to fix.
	if len(checks) > 0 {
		note := fmt.Sprintf("CI tested the published commit %s (this task's own change squashed onto its parent); its tree is the one the task's gated head publishes to now, so the local head differs from it only by the parent.", rec.SHA)
		if s := strings.TrimSpace(checks[0].Summary); s != "" {
			note += "\n" + s
		}
		checks[0].Summary = note
	}
	what := fmt.Sprintf("keeper: CI failed at %s: %s", strx.Short(rec.SHA), strings.Join(names, ", "))
	goalID, _ := store.SplitTaskID(id)
	if _, err := k.Store.AppendEvent(ctx, CIFixStartedEvent, goalID, id, map[string]any{"seq": rec.Seq, "sha": rec.SHA}); err != nil {
		return fmt.Errorf("record that the fixer starts on the CI failure of %s: %w", id, err)
	}
	if err := k.Pipeline.RecordCIFailure(ctx, id, rec.SHA, checks); err != nil {
		return k.claims().Block(ctx, id, fmt.Sprintf("%s; the failure could not be recorded for the fixer: %v", what, err))
	}
	if err := k.claims().Activity(ctx, id, "fix"); err != nil {
		return err
	}
	k.claims().Logf("%s: CI failed at %s (%s); running the fixer", id, strx.Short(rec.SHA), strings.Join(names, ", "))
	// The published commit is a squash, so whether the fixer committed anything shows in the
	// task branch's head before and after its run.
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return fmt.Errorf("load the branch of %s before the CI fixer: %w", id, err)
	}
	var out pipeline.Outcome
	var before, after string
	if err := k.lockTask(ctx, id, func(lctx context.Context) (err error) {
		head := func() (string, error) {
			sha, err := gitx.RevParse(lctx, k.Paths.Root, "refs/heads/"+br.Name)
			if err != nil {
				return "", fmt.Errorf("read the head of %s to see whether the CI fixer changed %s; restore the branch and retry: %w", br.Name, id, err)
			}
			return sha, nil
		}
		if before, err = head(); err != nil {
			return err
		}
		if out, err = k.Pipeline.Run(pipeline.WithAttemptOrigin(lctx, store.OriginKeepCIFix), id); err != nil {
			return fmt.Errorf("fixer for %s: %w", id, err)
		}
		after, err = head()
		return err
	}); err != nil {
		return err
	}
	if after == before {
		if err := k.Store.SetTaskStatus(ctx, id, store.TaskPublished, "", ""); err != nil {
			return fmt.Errorf("record %s as published again after the CI fixer changed nothing: %w", id, err)
		}
		if _, err := k.Store.AppendEvent(ctx, CIFixNothingEvent, goalID, id, map[string]any{"seq": rec.Seq, "sha": rec.SHA}); err != nil {
			return fmt.Errorf("record that the CI fixer found nothing to change in %s: %w", id, err)
		}
		k.claims().Logf("%s: CI fixer found nothing to change; left published", id)
		return nil
	}
	if out.Status != store.TaskVerified {
		return k.claims().Block(ctx, id, fmt.Sprintf("%s; the fixer did not get it verified: %s", what, out.Reason))
	}
	// The fixer kept the approval while it ran (for recovery should it be killed); its
	// commits are new code.
	if err := k.Store.ClearApproval(ctx, id, "keeper: the CI fixer changed the published task"); err != nil {
		return fmt.Errorf("%s: %w", id, err)
	}
	k.res.Fixed = append(k.res.Fixed, id)
	k.claims().Logf("%s: fixed at %s", id, strx.Short(out.HeadSHA))
	// The review branch still holds the old head: the task stays published, so that the
	// re-publish is an update (on_update runs) rather than a first publish.
	if err := k.Store.SetTaskStatus(ctx, id, store.TaskPublished, "", ""); err != nil {
		return fmt.Errorf("record %s as published again after the CI fix: %w", id, err)
	}
	return k.republish(ctx, id)
}

// ciTreeDiffers re-publishes the claimed published task id instead of fixing the CI failure
// rec when the tree of the commit CI tested differs from the tree Publish would build now from
// the task's gated head: the published commit was built on a parent that lacked something, or
// the parent moved, so the failure may not be the task's. A publish refusal (such as a parent
// lacking a landed dependency) is reported by the re-publish, never turned into a fixer run. It
// reports whether it re-published; the next poll queries CI at the new head.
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
			return ciTarget{}, fmt.Errorf("remote %s has no branch %s: %w", k.Cfg.Remote, k.Cfg.BaseBranch, err)
		}
	}
	return c, nil
}

// ciStaleBase restacks the claimed published task id instead of fixing the CI failure rec when
// the failing run's base is behind the task's restack target (the remote base tip when its
// dependencies landed or it has none, otherwise its parent's head): the failure may come from
// the old base. moved says the failure was already acted on and the target moved since. It
// reports whether it restacked; the next poll queries CI at the new head.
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
		// Whether the base is stale cannot be told: neither restacked nor fixed.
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
	if t.Status != store.TaskPublished || br.PublishedSHA != published {
		return true, nil
	}
	return true, k.republish(ctx, id)
}
