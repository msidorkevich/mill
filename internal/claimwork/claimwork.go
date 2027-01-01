// Package claimwork holds the helpers sync and the keeper share to change one claimed task at a
// time: claiming it (WithClaim), recording what is being done on the claim (Activity),
// blocking it, holding its worktree (LockWorktree) and checking that worktree before a
// restack (Preflight).
//
// It lives in its own package because the keeper imports the syncer. Each caller keeps its own
// result type: a Worker reports busy and blocked tasks through callbacks.
package claimwork

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/wtsave"
)

// Background is the pipelined step of the task being worked on (syncer.Step): work it defers
// goes on in the background once the claimed part succeeds, holding the claim.
type Background interface {
	// Pending reports whether work was deferred and has not started.
	Pending() bool
	// Start runs the deferred work in the background; it calls release when done.
	Start(ctx context.Context, release func() error)
	// Drop discards the deferred work.
	Drop()
}

// Worker holds what the helpers need. The zero value of the optional fields is safe.
type Worker struct {
	Store   *store.Store
	Claimer store.Claimer
	Out     io.Writer // one progress line per action; nil discards

	// Used for the publish options (PublishOptions).
	Cfg              config.Config
	Paths            project.Paths
	Host             host.Host
	MaxParallelGates int
	GateSlotPoll     time.Duration
	// LandParent lands a stacked parent the forge reported merged (publish.Options.LandParent);
	// nil turns the publish's forge checks off.
	LandParent func(ctx context.Context, parentID string) (landed bool, err error)
	// DetectLanding is the merge detection the publish's parent check runs on a published
	// parent (publish.Options.DetectLanding); nil uses the publish's ancestor check.
	DetectLanding func(ctx context.Context, parentID string) (method, commit string, err error)

	// Who prefixes the reasons Preflight blocks a task with, e.g. "sync".
	Who string
	// Verb is what Preflight says the worktree cannot be, e.g. "restacked".
	Verb string

	// OnBusy is called for a task WithClaim leaves unchanged because it is busy.
	OnBusy func(id, doing string)
	// OnBlocked is called for a task Block, BlockPublish or BlockRestack blocked.
	OnBlocked func(id, reason string)
	// Step is the pipelined step of the task; nil runs everything inline.
	Step Background
}

// PublishOptions are the publish options for task id.
func (w *Worker) PublishOptions(id string) publish.Options {
	return publish.Options{Store: w.Store, Cfg: w.Cfg, Paths: w.Paths, Host: w.Host, TaskID: id, Out: w.Out,
		MaxParallelGates: w.MaxParallelGates, GateSlotPoll: w.GateSlotPoll, LandParent: w.LandParent,
		DetectLanding: w.DetectLanding}
}

// Logf writes one progress line to Out.
func (w *Worker) Logf(format string, a ...any) {
	if w.Out != nil {
		fmt.Fprintf(w.Out, format+"\n", a...)
	}
}

// WithClaim claims task id, runs fn and releases the claim, also when fn fails. fn runs only
// when the task still has status once claimed, counting all published statuses as one
// (store.SameStatus). A busy task is reported to OnBusy and fn does not run. When fn
// succeeded and deferred work on Step, that work keeps the claim and releases it when done. A
// claim the claimer already held (the scheduler's, while its auto-publish drains the task it
// has just run) is kept: releasing it would let another process take the task between two
// steps of its holder.
func (w *Worker) WithClaim(ctx context.Context, id, status string, fn func() error) error {
	had := false
	if w.Claimer.Owner != "" {
		var err error
		if had, err = w.Store.HoldsClaim(ctx, w.Claimer, id); err != nil {
			return err
		}
	}
	err := w.Store.ClaimTasks(ctx, w.Claimer, []string{id})
	var busy *store.BusyError
	if errors.As(err, &busy) {
		if w.OnBusy != nil {
			w.OnBusy(id, busy.Doing)
		}
		w.Logf("%s: busy (%s); left unchanged", id, busy.Doing)
		return nil
	}
	if err != nil {
		return err
	}
	ferr := func() error {
		t, err := w.Store.GetTask(ctx, id)
		if err != nil || !store.SameStatus(t.Status, status) {
			return err // changed since it was read: leave it to the next pass
		}
		return fn()
	}()
	release := func() error { return w.Store.ReleaseClaims(context.WithoutCancel(ctx), w.Claimer, []string{id}) }
	if had {
		release = func() error { return nil } // its holder releases it
	}
	if w.Step != nil && w.Step.Pending() {
		if ferr == nil {
			// The gate and publish go on in the background; they keep the claim.
			w.Step.Start(ctx, release)
			return nil
		}
		w.Step.Drop()
	}
	if rerr := release(); rerr != nil {
		return errors.Join(ferr, rerr)
	}
	return ferr
}

// Activity records step as what is being done with the claimed task id, as
// "<role>: <step>" (the claimer's role, or its command when it has no role). Without a
// Claimer (work run under its caller's claim) it records nothing.
func (w *Worker) Activity(ctx context.Context, id, step string) error {
	if w.Claimer.Owner == "" {
		return nil
	}
	label := w.Claimer.Role
	if label == "" {
		label = w.Claimer.Command
	}
	if err := w.Store.SetClaimActivity(ctx, w.Claimer, id, label+": "+step); err != nil {
		// A task that landed meanwhile had its claim released when it landed.
		if gerr := w.Gone(ctx, id); gerr != nil {
			return gerr
		}
		return fmt.Errorf("%s: record step %q on its claim: %w", id, step, err)
	}
	return nil
}

// GoneError says that a task landed or was dropped while it was being worked on, for example
// by another step of the same pass, which released its claim when it landed it. It is not a
// failure of the task: the caller skips it.
type GoneError struct {
	TaskID string
	Status string
}

func (e *GoneError) Error() string {
	return fmt.Sprintf("%s is %s", e.TaskID, e.Status)
}

// Gone re-reads task id and returns a *GoneError when it has landed or was dropped, nil when
// it has not. A failed read is returned as the error.
func (w *Worker) Gone(ctx context.Context, id string) error {
	t, err := w.Store.GetTask(ctx, id)
	if err != nil {
		return fmt.Errorf("%s: re-read its status: %w", id, err)
	}
	if t.Status == store.TaskLanded || t.Status == store.TaskDropped {
		return &GoneError{TaskID: id, Status: t.Status}
	}
	return nil
}

// RestackBlocked reports whether t is blocked because a restack of its branch conflicted.
func RestackBlocked(t store.Task) bool {
	return t.Status == store.TaskBlocked && t.RestackBlockedFrom != ""
}

// hostFailed returns an error wrapping host.ErrHost when reason or one of failure names a host
// failure (host.IsHostFailureText, host.IsHostFailure), such as git failing with `No user
// exists for uid 501`: the task is not to blame, so it is not blocked and is tried again once
// the host works. Otherwise it returns nil.
func hostFailed(id, reason string, failure ...error) error {
	hostErr := host.IsHostFailureText(reason)
	for _, f := range failure {
		hostErr = hostErr || host.IsHostFailure(f)
	}
	if !hostErr {
		return nil
	}
	return &hostNotBlocked{fmt.Sprintf("%s: not blocked: the host failed: %s; it is tried again once the host works", id, reason)}
}

// hostNotBlocked is hostFailed's error: its message names the task and the host failure, and
// it matches host.ErrHost.
type hostNotBlocked struct{ msg string }

func (e *hostNotBlocked) Error() string { return e.msg }
func (e *hostNotBlocked) Unwrap() error { return host.ErrHost }

// Block blocks task id with reason. A task that landed or was dropped meanwhile is not
// blocked: Block returns a *GoneError. A reason that names a host failure blocks nothing:
// Block returns an error wrapping host.ErrHost (hostFailed).
func (w *Worker) Block(ctx context.Context, id, reason string) error {
	if err := hostFailed(id, reason); err != nil {
		return err
	}
	if err := w.Gone(ctx, id); err != nil {
		return err
	}
	if err := w.Store.SetTaskStatus(ctx, id, store.TaskBlocked, "", reason); err != nil {
		if gerr := w.Gone(ctx, id); gerr != nil {
			return gerr
		}
		return fmt.Errorf("block %s (%s): %w", id, reason, err)
	}
	w.blocked(id, reason)
	return nil
}

// BlockWithClear blocks task id with reason and records c as what clears the block
// (store.BlockWithClear). It applies Block's guards: a task that landed or was dropped
// meanwhile is not blocked (a *GoneError), and a reason that names a host failure blocks
// nothing (hostFailed).
func (w *Worker) BlockWithClear(ctx context.Context, id, reason string, c store.BlockClear) error {
	if err := hostFailed(id, reason); err != nil {
		return err
	}
	if err := w.Gone(ctx, id); err != nil {
		return err
	}
	if err := w.Store.BlockWithClear(ctx, id, reason, c); err != nil {
		if gerr := w.Gone(ctx, id); gerr != nil {
			return gerr
		}
		return fmt.Errorf("block %s (%s): %w", id, reason, err)
	}
	w.blocked(id, reason)
	return nil
}

// BlockPublish blocks task id with reason because publishing its approved, verified attempt
// failed, keeping the approval (store.BlockPublishCause). attempt is the approved attempt.
// failure is the publish's error, if the publish is what failed: a publish.BaseMovedRefusal is
// recorded as the block's cause (store.PublishBlockBaseMoved), anything else leaves it empty. A
// task that landed or was dropped meanwhile is not blocked: BlockPublish returns a *GoneError.
// A reason or failure that names a host failure blocks nothing (hostFailed).
func (w *Worker) BlockPublish(ctx context.Context, id string, attempt int, reason string, failure ...error) error {
	if err := hostFailed(id, reason, failure...); err != nil {
		return err
	}
	if err := w.Gone(ctx, id); err != nil {
		return err
	}
	cause := ""
	if publish.BaseMovedRefusal(errors.Join(failure...)) {
		cause = store.PublishBlockBaseMoved
	}
	if err := w.Store.BlockPublishCause(ctx, id, attempt, reason, cause); err != nil {
		if gerr := w.Gone(ctx, id); gerr != nil {
			return gerr
		}
		return fmt.Errorf("block %s (%s): %w", id, reason, err)
	}
	w.blocked(id, reason)
	return nil
}

// BlockRestack blocks t because its restack could not be done, recording the status it had
// (or had before an earlier restack blocked it) so that a later sync retries the restack. A
// task that landed or was dropped meanwhile is not blocked: BlockRestack returns a *GoneError.
// A reason that names a host failure blocks nothing (hostFailed). A budget recorded as what
// clears t's earlier block is dropped; RecordBudget records the one of this block.
func (w *Worker) BlockRestack(ctx context.Context, t store.Task, reason string) error {
	if err := hostFailed(t.ID, reason); err != nil {
		return err
	}
	from := t.Status
	if RestackBlocked(t) {
		from = t.RestackBlockedFrom
	}
	if err := w.Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := w.Store.BlockRestack(ctx, t.ID, from, reason); err != nil {
		if gerr := w.Gone(ctx, t.ID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("block %s (%s): %w", t.ID, reason, err)
	}
	w.blocked(t.ID, reason)
	return w.RecordBudget(ctx, t, "")
}

// RecordBudget records that the block t just got waits for more budget of ref, a task or goal
// id. With an empty ref no budget caused the block: a budget that t, as it was read before the
// block, waited for is dropped, since a blocked task blocked again keeps its clear condition.
func (w *Worker) RecordBudget(ctx context.Context, t store.Task, ref string) error {
	var c store.BlockClear
	if ref != "" {
		c = store.BlockClear{Kind: store.ClearBudget, Ref: ref}
	} else if t.BlockClear == nil || t.BlockClear.Kind != store.ClearBudget {
		return nil
	}
	if err := w.Store.SetBlockClear(context.WithoutCancel(ctx), t.ID, c); err != nil {
		if gerr := w.Gone(ctx, t.ID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("%s is blocked, but whether a budget clears the block was not recorded: %w; retry it by hand with `mill task retry %s`", t.ID, err, t.ID)
	}
	return nil
}

// Hold blocks t as a restack block because its gate was flaky (fe) at its head: it keeps its
// approval and published commit, and no pass gates that head again. A task that landed or was
// dropped meanwhile is not held: Hold returns a *GoneError.
func (w *Worker) Hold(ctx context.Context, t store.Task, fe *publish.FlakyGateError) error {
	from := t.Status
	if RestackBlocked(t) {
		from = t.RestackBlockedFrom
	}
	if err := w.Gone(ctx, t.ID); err != nil {
		return err
	}
	if err := fe.Hold(ctx, w.Store, from); err != nil {
		if gerr := w.Gone(ctx, t.ID); gerr != nil {
			return gerr
		}
		return fmt.Errorf("hold %s for its flaky gate (%s): %w", t.ID, fe.Reason, err)
	}
	w.blocked(t.ID, fe.Reason)
	return w.RecordBudget(ctx, t, "")
}

// ReportHeld reports task id, which a publish held for a flaky gate (publish.FlakyHeld), as
// blocked with reason. It changes nothing: the publish already did.
func (w *Worker) ReportHeld(id, reason string) { w.blocked(id, reason) }

// FlakyHeld reports whether t, with branch br, is held: blocked as a restack is, at a head
// whose gate was flaky.
func FlakyHeld(t store.Task, br store.Branch) bool { return RestackBlocked(t) && br.FlakyAtHead() }

func (w *Worker) blocked(id, reason string) {
	if w.OnBlocked != nil {
		w.OnBlocked(id, reason)
	}
	w.Logf("%s: blocked: %s", id, reason)
}

// blockPreflight blocks t because its worktree cannot be restacked. A task already blocked by
// a restack stays a restack block, so later syncs keep retrying it.
func (w *Worker) blockPreflight(ctx context.Context, t store.Task, reason string) error {
	if RestackBlocked(t) {
		return w.BlockRestack(ctx, t, reason)
	}
	return w.Block(ctx, t.ID, reason)
}

// LockWorktree holds the task worktree wt exclusively (gitx.LockWorktree) while body runs with
// a context that holds it; nested calls made with that context re-enter the lock. A wt that is
// not a checkout of branch cannot be locked: body runs unlocked, so that Preflight reports it.
// When locking fails because ctx is done, the context error is returned and body does not run.
func LockWorktree(ctx context.Context, wt, branch string, body func(ctx context.Context) error) error {
	lctx, unlock, err := gitx.LockWorktree(ctx, wt)
	if err != nil {
		if cerr := ctx.Err(); cerr != nil {
			if errors.Is(err, cerr) {
				return err
			}
			return fmt.Errorf("%w (%v)", cerr, err)
		}
		if gitx.IsWorktreeOn(ctx, wt, branch) {
			return err
		}
		return body(ctx)
	}
	defer unlock()
	return body(lctx)
}

// Preflight checks the task's worktree can be restacked onto onto: it has a starting point and
// is a checkout of the branch at the recorded head. Uncommitted changes, or a merge or rebase
// left halfway, are saved to a patch under Paths.Runs and the worktree is reset (wtsave.Save)
// before the head is checked; without a runs directory they block the task instead. A failed
// check blocks the task (a task blocked by an earlier restack stays a restack block) and
// returns ok false. A failed save is returned as the error.
func (w *Worker) Preflight(ctx context.Context, t store.Task, br store.Branch, onto string) (bool, error) {
	if br.StartSHA == "" && br.BaseSHA == "" {
		return false, w.blockPreflight(ctx, t, fmt.Sprintf("%s: no recorded starting point, so its own commits cannot be told apart; run `mill task rebase %s` once its branch is where it should start from", w.Who, t.ID))
	}
	if !gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
		return false, w.blockPreflight(ctx, t, fmt.Sprintf("%s: worktree %s is not a checkout of %s, so it cannot be %s onto %s; restore it", w.Who, br.Worktree, br.Name, w.Verb, onto))
	}
	dirty, err := gitx.HasChanges(ctx, br.Worktree)
	if err != nil {
		return false, err
	}
	if !dirty {
		if dirty, err = halfway(ctx, br.Worktree); err != nil {
			return false, err
		}
	}
	if dirty {
		if w.Paths.Runs == "" {
			return false, w.blockPreflight(ctx, t, fmt.Sprintf("%s: worktree %s has uncommitted changes, so it cannot be %s onto %s; commit or discard them (mill has no runs directory to save them to)", w.Who, br.Worktree, w.Verb, onto))
		}
		saved, err := wtsave.Save(ctx, w.Store, w.Paths.Runs, t.ID, br.Worktree, "", fmt.Sprintf("%s found uncommitted changes before the task was %s onto %s", w.Who, w.Verb, onto))
		if err != nil {
			return false, err
		}
		if saved.Saved {
			w.Logf("%s: saved the uncommitted changes of %s to %s and reset it; apply them with `git apply %s`", t.ID, br.Worktree, saved.Patch, saved.Patch)
		}
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return false, err
	}
	if head != br.HeadSHA {
		reason, err := w.movedHeadReason(ctx, t, br, head)
		if err != nil {
			return false, err
		}
		return false, w.blockPreflight(ctx, t, reason)
	}
	return true, nil
}

// halfway reports whether a merge or rebase is left halfway in worktree wt.
func halfway(ctx context.Context, wt string) (bool, error) {
	rebase, err := gitx.RebaseInProgress(ctx, wt)
	if err != nil {
		return false, fmt.Errorf("check for a rebase left halfway in %s: %w; check that it is a git worktree", wt, err)
	}
	if rebase {
		return true, nil
	}
	merge, err := gitx.GitPathExists(ctx, wt, "MERGE_HEAD")
	if err != nil {
		return false, fmt.Errorf("check for a merge left halfway in %s: %w; check that it is a git worktree", wt, err)
	}
	return merge, nil
}

// movedHeadReason says why a branch at head, not at its recorded head, is not restacked. When
// head descends from the recorded head, a person most likely committed on the branch: the
// reason names the first such commit (short sha and subject), how many follow it, and the
// commands that keep it (`mill task retry`) or drop it (`git reset`, then `mill task rebase`).
func (w *Worker) movedHeadReason(ctx context.Context, t store.Task, br store.Branch, head string) (string, error) {
	ancestor, err := gitx.IsAncestor(ctx, br.Worktree, br.HeadSHA, head)
	if err != nil {
		return "", fmt.Errorf("%s: check whether %s descends from its recorded head %s: %w", w.Who, br.Name, strx.Short(br.HeadSHA), err)
	}
	drop := fmt.Sprintf("run `git -C %s reset --hard %s`, then `mill task rebase %s`", br.Worktree, strx.Short(br.HeadSHA), t.ID)
	if !ancestor {
		return fmt.Sprintf("%s: branch %s is at %s, which does not contain the head mill recorded (%s), so it was not %s; it was probably rewritten by hand. To keep it as it is, run `mill task retry %s` so mill runs the task again on it and records it; to go back to the recorded head, %s",
			w.Who, br.Name, strx.Short(head), strx.Short(br.HeadSHA), w.Verb, t.ID, drop), nil
	}
	out, err := gitx.Run(ctx, br.Worktree, "rev-list", "--reverse", br.HeadSHA+".."+head)
	if err != nil {
		return "", fmt.Errorf("%s: list the commits of %s after its recorded head %s: %w", w.Who, br.Name, strx.Short(br.HeadSHA), err)
	}
	commits := strings.Fields(out)
	if len(commits) == 0 {
		return "", fmt.Errorf("%s: branch %s is at %s, not at its recorded head %s, yet no commit follows the recorded head; run `git -C %s log` to see where it is", w.Who, br.Name, strx.Short(head), strx.Short(br.HeadSHA), br.Worktree)
	}
	subject, err := gitx.Run(ctx, br.Worktree, "log", "-1", "--format=%s", commits[0])
	if err != nil {
		return "", fmt.Errorf("%s: read the subject of commit %s on %s: %w", w.Who, strx.Short(commits[0]), br.Name, err)
	}
	more, it := "", "it"
	if n := len(commits) - 1; n == 1 {
		more, it = " and 1 more commit", "them"
	} else if n > 1 {
		more, it = fmt.Sprintf(" and %d more commits", n), "them"
	}
	return fmt.Sprintf("%s: branch %s has commit %s %q%s after the head mill recorded (%s), probably added by hand, so it was not %s. To keep %s, run `mill task retry %s` so mill runs the task again on top of %s and records %s; to drop %s, %s",
		w.Who, br.Name, strx.Short(commits[0]), subject, more, strx.Short(br.HeadSHA), w.Verb, it, t.ID, it, it, it, drop), nil
}
