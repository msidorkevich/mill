package syncer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// RestackOps are the restack helpers the syncer and the keeper share. The caller supplies its
// claims, the prefix its block reasons start with, its advice texts and where results go.
type RestackOps struct {
	Store  *store.Store
	Worker *claimwork.Worker // claims, logs and blocks the task
	Cfg    config.Config
	Paths  project.Paths
	// Prefix starts every block reason: the caller's name and a colon.
	Prefix string
	// MoveAdvice ends the reason MoveFailed blocks a task with, after "the branch is unchanged";
	// it includes its leading separator, e.g. ". Run `mill keep` …".
	MoveAdvice string
	// LandPublished marks task id landed when its commit published reached the base branch
	// (LandPublished builds it from Options) and reports whether it did. DeletedReviewBranch
	// fails without it.
	LandPublished func(ctx context.Context, id, published string) (bool, error)
	// OnRepublished and OnNeedsRepublish receive what Republish reports; nil discards.
	OnRepublished    func(Republished)
	OnNeedsRepublish func(NeedsRepublish)
}

// Unchanged reports whether br's worktree is clean on br.Name at br.HeadSHA, with no rebase
// in progress (a rebase detaches HEAD from the branch).
func Unchanged(ctx context.Context, br store.Branch) bool {
	if br.Worktree == "" || br.Name == "" || br.HeadSHA == "" {
		return false
	}
	head, err := gitx.Run(ctx, br.Worktree, "symbolic-ref", "-q", "--short", "HEAD")
	if err != nil || strings.TrimSpace(head) != br.Name {
		return false
	}
	sha, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil || sha != br.HeadSHA {
		return false
	}
	dirty, err := gitx.HasChanges(ctx, br.Worktree)
	return err == nil && !dirty
}

// MoveFailed handles a move of t (br) onto onto at ontoSHA that returned err (for example, the
// resolver agent could not run). A task that landed or was dropped meanwhile returns the
// claimwork.GoneError. When the branch is verifiably back at its old head, the task is blocked
// with "<Prefix> <verb> onto <onto> (<sha>) failed: <err>; the branch is unchanged<MoveAdvice>",
// so the rest of the pass goes on; otherwise err is returned.
func (o RestackOps) MoveFailed(ctx context.Context, t store.Task, br store.Branch, verb, onto, ontoSHA string, err error) error {
	if gerr := o.Worker.Gone(ctx, t.ID); gerr != nil {
		return gerr
	}
	if ctx.Err() != nil || !Unchanged(ctx, br) {
		return err
	}
	return o.Worker.BlockRestack(ctx, t, fmt.Sprintf("%s %s onto %s (%s) failed: %v; the branch is unchanged%s",
		o.Prefix, verb, onto, strx.Short(ontoSHA), err, o.MoveAdvice))
}

// FailedParent waits for the parents restacked in the same goal and returns the first whose
// gate failed, "" when none did (or step is nil: the task is not pipelined).
func FailedParent[R any](ctx context.Context, step *Step[R]) (string, error) {
	if step == nil {
		return "", nil
	}
	return step.WaitParents(ctx)
}

// RestoreStatus gives t, blocked by a restack, back the status it had before and returns t as
// it is now; restored reports whether it did. Any other task is returned as it is.
func (o RestackOps) RestoreStatus(ctx context.Context, t store.Task) (_ store.Task, restored bool, _ error) {
	if !claimwork.RestackBlocked(t) {
		return t, false, nil
	}
	from := t.RestackBlockedFrom
	if err := o.Store.SetTaskStatus(ctx, t.ID, from, "", ""); err != nil {
		return t, false, fmt.Errorf("%s was restacked but restoring its status %s failed: %w", t.ID, from, err)
	}
	t.Status, t.Reason, t.RestackBlockedFrom = from, "", ""
	o.Worker.Logf("%s: restack succeeded; %s again", t.ID, from)
	return t, true, nil
}

// SetMovePhase records phase as the move phase of the claimed task id (store.SetMovePhase).
// The step that sets it clears it on every path, with a deferred ClearMovePhase.
func (o RestackOps) SetMovePhase(ctx context.Context, id, phase string) error {
	if err := o.Store.SetMovePhase(ctx, id, phase, ""); err != nil {
		return fmt.Errorf("%s: record move phase %q on its claim: %w", id, phase, err)
	}
	return nil
}

// ClearMovePhase clears the move phase of task id, also when ctx is cancelled, and returns err,
// how the step ended, joined with a failure to clear.
func (o RestackOps) ClearMovePhase(ctx context.Context, id string, err error) error {
	if perr := o.SetMovePhase(context.WithoutCancel(ctx), id, ""); perr != nil {
		return errors.Join(err, perr)
	}
	return err
}

// Republishing configures one Republish.
type Republishing struct {
	Activity string // the claim activity while it publishes, e.g. "push"
	SkipGate bool   // publish.Options.SkipGate
	// Serialize serializes the publishes of a pipelined goal; nil publishes at once.
	Serialize func(func())
	// Failed is what a block reason says after the prefix, before the error, e.g.
	// "re-publishing failed".
	Failed string
	// WaitingAdvice, when set, is what to do next about a task waiting for its parent; it is
	// logged after the refusal. "" logs nothing more.
	WaitingAdvice func(r publish.RepublishResult) string
	// PrevPRURL, when set, reads the pull request URL recorded before the publish; a different
	// URL the hook prints is reported in Republished.PRURL and PrevPRURL.
	PrevPRURL func(ctx context.Context, id string) (string, error)
	// Log, when set, logs a successful republish instead of the default line.
	Log func(rp Republished)
	// OnConflict, when set, receives a task whose re-publish was refused for a conflict (with the
	// base or with the commit it goes on, publish.Conflict) instead of Worker.Block. It moves the
	// task, e.g. resolves the conflict, and reports moved=true when the task has a new head:
	// Republish then publishes once more, on the reloaded task, and a failure of that publish goes
	// the usual way without another OnConflict. With moved=false and a nil error it has left the
	// task in its final state (blocked or waiting) and Republish returns nil without blocking.
	OnConflict func(ctx context.Context, t store.Task) (moved bool, err error)
}

// Republish pushes the published task t again. A refusal by the dependency rule leaves it
// published and reports it as waiting for its parent; a parent check that cannot decide returns
// its error and leaves it published; a deleted review branch goes to DeletedReviewBranch; any
// other failure blocks it with "<Prefix> <Failed>: <err>". The claim's move phase reads
// "re-publishing" meanwhile (a gate the publish runs advances it) and is cleared at the end.
func (o RestackOps) Republish(ctx context.Context, t store.Task, rp Republishing) (err error) {
	// Never push onto the review branch of a task that landed since it was read.
	if err := o.Worker.Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := o.Worker.Activity(ctx, t.ID, rp.Activity); err != nil {
		return err
	}
	defer func() {
		err = o.ClearMovePhase(ctx, t.ID, err)
	}()
	if err := o.SetMovePhase(ctx, t.ID, store.MovePhaseRepublishing); err != nil {
		return err
	}
	prevURL := ""
	if rp.PrevPRURL != nil {
		u, err := rp.PrevPRURL(ctx, t.ID)
		if err != nil {
			return err
		}
		prevURL = u
	}
	po := o.Worker.PublishOptions(t.ID)
	po.Out = nil // the result reports the publish itself
	po.SkipGate = rp.SkipGate
	// Republish checks the parent first (publish.ParentState): never into a parent branch
	// merged or deleted since the pass fetched.
	r := publish.Republish(ctx, po, rp.Serialize)
	if rp.OnConflict != nil && r.Outcome != publish.Published && publish.Conflict(r.Err) {
		moved, cerr := rp.OnConflict(ctx, t)
		if cerr != nil {
			return errors.Join(r.Err, fmt.Errorf("%s: moving the task after its re-publish was refused for a conflict failed: %w", t.ID, cerr))
		}
		if !moved {
			return nil
		}
		nt, gerr := o.Store.GetTask(ctx, t.ID)
		if gerr != nil {
			return errors.Join(r.Err, fmt.Errorf("%s was moved after a conflict but reloading it to publish it again failed: %w", t.ID, gerr))
		}
		t = nt
		po = o.Worker.PublishOptions(t.ID)
		po.Out = nil
		po.SkipGate = rp.SkipGate
		r = publish.Republish(ctx, po, rp.Serialize)
	}
	pr, err := r.Result, r.Err
	if r.Outcome == publish.WaitingForParent {
		if o.OnNeedsRepublish != nil {
			o.OnNeedsRepublish(NeedsRepublish{TaskID: t.ID, After: r.Parent, Reason: err.Error()})
		}
		next := ""
		if rp.WaitingAdvice != nil {
			next = rp.WaitingAdvice(r)
		}
		if next != "" {
			o.Worker.Logf("%s: not re-published yet: %v; %s", t.ID, err, next)
		} else {
			o.Worker.Logf("%s: not re-published yet: %v", t.ID, err)
		}
		return nil
	}
	if sha, ok := publish.AlreadyPublished(err); ok {
		// review/<task> already holds this tree on this parent, e.g. because the publish's
		// parent check retargeted it onto the base branch before the branch was restacked.
		o.Worker.Logf("%s: already published at %s; nothing to push", t.ID, strx.Short(sha))
		return nil
	}
	if reason, ok := publish.FlakyHeld(err); ok {
		o.Worker.ReportHeld(t.ID, reason)
		return nil
	}
	if r.Outcome != publish.Published {
		var ce *publish.ParentCheckError
		if errors.As(err, &ce) {
			// The parent check could not decide: nothing was pushed and the task stays published.
			return err
		}
		var de *publish.BranchDeletedError
		if errors.As(err, &de) {
			return o.DeletedReviewBranch(ctx, t, err, rp.Failed)
		}
		var pe *publish.PushRefusedError
		if errors.As(err, &pe) {
			return o.BlockPushRefused(ctx, t, pe)
		}
		return o.Worker.Block(ctx, t.ID, fmt.Sprintf("%s %s: %v", o.Prefix, rp.Failed, err))
	}
	res := Republished{TaskID: t.ID, Ref: pr.Ref, SHA: pr.SHA, Parent: pr.Parent}
	if prevURL != "" && pr.PRURL != "" && pr.PRURL != prevURL {
		res.PRURL, res.PrevPRURL = pr.PRURL, prevURL
	}
	if o.OnRepublished != nil {
		o.OnRepublished(res)
	}
	switch {
	case rp.Log != nil:
		rp.Log(res)
	case res.PRURL != "":
		o.Worker.Logf("%s: republished %s at %s (parent %s); the hook opened a new pull request %s (was %s)", t.ID, pr.Ref, strx.Short(pr.SHA), strx.Short(pr.Parent), res.PRURL, res.PrevPRURL)
	default:
		o.Worker.Logf("%s: republished %s at %s (parent %s)", t.ID, pr.Ref, strx.Short(pr.SHA), strx.Short(pr.Parent))
	}
	publish.PrintHookReport(o.Worker.Out, os.Stderr, pr)
	return nil
}

// BlockPushRefused blocks t, whose re-publish the forge refused with pe, as a publish block at
// its approved attempt (claimwork.Worker.BlockPublish), with "<Prefix> push refused by the forge
// after N tries: <err>": `mill task retry` and `mill run --retry-blocked` then publish the
// verified head again without a new attempt. The approved attempt of a published task is its
// latest; a task with neither an approval nor a publish is blocked plainly.
func (o RestackOps) BlockPushRefused(ctx context.Context, t store.Task, pe *publish.PushRefusedError) error {
	tries := fmt.Sprintf("%d tries", pe.Tries)
	if pe.Tries == 1 {
		tries = "1 try"
	}
	reason := fmt.Sprintf("%s push refused by the forge after %s: %v", o.Prefix, tries, pe)
	if t.Status == store.TaskVerified && t.Approved && t.ApprovedAttempt > 0 {
		return o.Worker.BlockPublish(ctx, t.ID, t.ApprovedAttempt, reason, pe)
	}
	// A published task's approval was used up by its publish: the attempt it was published at,
	// its latest, is the approved one.
	attempt := 0
	if t.Approved {
		attempt = t.ApprovedAttempt
	}
	if store.IsPublished(t.Status) {
		n, err := o.Store.MaxAttemptN(ctx, t.ID)
		if err != nil {
			return fmt.Errorf("read the latest attempt of %s to block it after its refused push (%s): %w", t.ID, reason, err)
		}
		attempt = max(attempt, n)
	}
	if attempt <= 0 {
		return o.Worker.Block(ctx, t.ID, reason)
	}
	// The store takes a publish block of a blocked task only (store.BlockPublish): a published
	// one is blocked first, then marked with its approved attempt.
	if err := o.Worker.Block(ctx, t.ID, reason); err != nil {
		return err
	}
	if err := o.Store.BlockPublish(ctx, t.ID, attempt, reason); err != nil {
		return fmt.Errorf("%s is blocked (%s) but marking it a publish block failed: %w; run `mill task rebase %s` to publish it", t.ID, reason, err, t.ID)
	}
	return nil
}

// DeletedReviewBranch handles a re-publish of t that failed with pubErr because its review
// branch was deleted: t is marked landed when its published commit reached the base branch,
// blocked with MergedIntoLandedParentReason when its review was merged into a landed parent's
// branch, and blocked with "<Prefix> <failed>: <pubErr>" otherwise.
func (o RestackOps) DeletedReviewBranch(ctx context.Context, t store.Task, pubErr error, failed string) error {
	br, err := o.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", t.ID, t.Status, err)
	}
	if br.PublishedSHA != "" {
		if o.LandPublished == nil {
			return fmt.Errorf("cannot tell whether %s landed: no landing detection was configured (RestackOps.LandPublished); this is a bug in mill", t.ID)
		}
		landed, err := o.LandPublished(ctx, t.ID, br.PublishedSHA)
		if err != nil || landed {
			return err
		}
	}
	_, parentRef, ok, err := MergedIntoLandedParent(ctx, o.Store, o.Paths.Root, o.Cfg.Remote, t, br)
	if err != nil {
		return fmt.Errorf("check where the review of %s was merged: %w", t.ID, err)
	}
	if ok {
		return o.Worker.Block(ctx, t.ID, MergedIntoLandedParentReason(t.ID, parentRef, o.Cfg.BaseBranch))
	}
	return o.Worker.Block(ctx, t.ID, fmt.Sprintf("%s %s: %v", o.Prefix, failed, pubErr))
}

// LandPublished is RestackOps.LandPublished for a caller that is not a syncer (the keeper): it
// detects the landing of task id from its published commit as a sync does and marks it landed
// as a sync does. Each landing is passed to onLanded (nil discards).
func LandPublished(o Options, onLanded func(Landed)) func(ctx context.Context, id, published string) (bool, error) {
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("sync")
	}
	return func(ctx context.Context, id, published string) (bool, error) {
		res := newResult(o)
		landed, err := newSyncer(o, &res, nil).landPublished(ctx, id, published)
		if onLanded != nil {
			for _, l := range res.Landed {
				onLanded(l)
			}
		}
		return landed, err
	}
}

// landPublished marks task id landed when its commit published reached the base branch and
// reports whether it did.
func (s *syncer) landPublished(ctx context.Context, id, published string) (bool, error) {
	method, commit, err := s.landedBy(ctx, id, published)
	if err != nil {
		return false, fmt.Errorf("merge detection for %s: %w", id, err)
	}
	if method == "" {
		return false, nil
	}
	return true, s.land(ctx, id, method, commit, map[string]string{"published_sha": published})
}
