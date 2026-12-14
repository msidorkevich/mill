// Package approvalq drains the approval queue: it publishes the approved verified tasks,
// dependencies first, and records why the ones a dependency holds back still wait. With
// publish = "auto" it first approves every verified task in scope at its latest attempt.
//
// Sync, keep and the keeper share it; each caller supplies the claim worker it works under.
package approvalq

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Published is a queued approval the drain published.
type Published struct {
	TaskID string `json:"task_id"`
	Ref    string `json:"ref"`
	SHA    string `json:"sha"`
}

// Waiting is a queued approval that still waits for a dependency, and why.
type Waiting struct {
	TaskID string `json:"task_id"`
	Reason string `json:"reason"`
	// MoveOnto is set when the task waits only because a landed dependency's branch is still
	// its base (NeedsMove): moving it onto MoveOnto, as `mill sync` does, lets it publish.
	MoveOnto string `json:"move_onto,omitempty"`
}

// Result is what the drain did with the approval queue.
type Result struct {
	Published []Published `json:"published"`
	Waiting   []Waiting   `json:"waiting"`
}

// Options configure a Drain.
type Options struct {
	Store  *store.Store
	Cfg    config.Config
	Worker *claimwork.Worker // claims each task; its publish options are used
	Goal   string            // "" = all goals
	// TaskIDs, when set, limits the drain to these tasks.
	TaskIDs []string
	Out     io.Writer // one progress line per action and the hook reports; nil discards
	// CallerMoves leaves out the progress line of a task that waits only to be moved onto its
	// base (Waiting.MoveOnto set): the caller moves it and reports what became of it.
	CallerMoves bool
}

type drainer struct {
	Options
	auto bool
	res  Result
}

// Drain publishes the approved verified tasks in scope, dependencies first. A refusal by the
// dependency rule leaves the approval queued (Result.Waiting); any other failure blocks the
// task. An approval of an attempt older than the task's latest one is cleared in manual mode
// and replaced by one of the latest attempt in auto mode. In auto mode every verified task in
// scope is approved first; without a usable remote it is approved but not published.
func Drain(ctx context.Context, o Options) (Result, error) {
	d := &drainer{Options: o, auto: o.Cfg.AutoPublish(),
		res: Result{Published: []Published{}, Waiting: []Waiting{}}}
	if d.auto {
		ids, err := d.approveVerified(ctx)
		if err != nil {
			return d.res, err
		}
		if reason := d.noRemote(ctx); reason != "" {
			for _, id := range ids {
				d.logf("%s: approved; it stays queued until a remote is set (%s)", id, reason)
			}
			return d.res, nil
		}
	}
	tasks, err := o.Store.ApprovedTasks(ctx)
	if err != nil {
		return d.res, fmt.Errorf("list the approved tasks: %w", err)
	}
	for _, t := range tasks {
		if !d.inScope(t.ID) {
			continue
		}
		// Reload: publishing an earlier task may have changed it.
		t, err := o.Store.GetTask(ctx, t.ID)
		if err != nil {
			return d.res, err
		}
		if !t.Approved || t.Status != store.TaskVerified {
			continue
		}
		if err := o.Worker.WithClaim(ctx, t.ID, store.TaskVerified, func() error { return d.publishQueued(ctx, t.ID) }); err != nil {
			return d.res, err
		}
	}
	return d.res, nil
}

// inScope reports whether task id is one the drain covers.
func (d *drainer) inScope(id string) bool {
	if g, _ := store.SplitTaskID(id); d.Goal != "" && g != d.Goal {
		return false
	}
	return len(d.TaskIDs) == 0 || slices.Contains(d.TaskIDs, id)
}

// approveVerified approves every verified task in scope at its latest attempt, unless it
// already is, each under its claim. It returns the tasks in scope approved at their latest
// attempt afterwards.
func (d *drainer) approveVerified(ctx context.Context) ([]string, error) {
	verified, err := d.Store.TaskSummaries(ctx, store.TaskVerified)
	if err != nil {
		return nil, fmt.Errorf("list the verified tasks: %w", err)
	}
	var approved []string
	for _, ts := range verified {
		if !d.inScope(ts.ID) {
			continue
		}
		ok := false
		err := d.Worker.WithClaim(ctx, ts.ID, store.TaskVerified, func() error {
			if err := d.approveLatest(ctx, ts.ID); err != nil {
				return err
			}
			ok = true
			return nil
		})
		if err != nil {
			return nil, err
		}
		if ok {
			approved = append(approved, ts.ID)
		}
	}
	return approved, nil
}

// approveLatest approves the claimed verified task id at its latest attempt unless its
// approval already is of that attempt.
func (d *drainer) approveLatest(ctx context.Context, id string) error {
	t, err := d.Store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	n, err := d.Store.MaxAttemptN(ctx, id)
	if err != nil {
		return fmt.Errorf("read the latest attempt of %s: %w", id, err)
	}
	if t.Approved && t.ApprovedAttempt >= n {
		return nil
	}
	if err := d.Store.ApproveTask(ctx, id, n); err != nil {
		return fmt.Errorf("auto-approve %s at attempt %d: %w", id, n, err)
	}
	if t.Approved {
		d.logf("%s: approval of attempt %d replaced by one of attempt %d (publish = auto)", id, t.ApprovedAttempt, n)
	} else {
		d.logf("%s: approved at attempt %d (publish = auto)", id, n)
	}
	return nil
}

// noRemote returns why no remote can be published to, "" when one can.
func (d *drainer) noRemote(ctx context.Context) string {
	if d.Cfg.Remote == "" {
		return "no remote is configured"
	}
	if _, err := gitx.RemoteURL(ctx, d.Worker.Paths.Root, d.Cfg.Remote); err != nil {
		return fmt.Sprintf("remote %q is not configured in git", d.Cfg.Remote)
	}
	return ""
}

// publishQueued publishes the claimed approved task id, or clears (manual) or renews (auto)
// a stale approval.
func (d *drainer) publishQueued(ctx context.Context, id string) error {
	t, err := d.Store.GetTask(ctx, id)
	if err != nil {
		return err
	}
	// Re-read under the claim: another drain may have published it since it was listed.
	if !t.Approved || t.Status != store.TaskVerified {
		return nil
	}
	if sha, done, err := d.alreadyPublished(ctx, t.ID); err != nil || done {
		if done {
			d.logf("%s: already published at %s with no new changes; left unchanged", t.ID, strx.Short(sha))
		}
		return err
	}
	n, err := d.Store.MaxAttemptN(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("read the latest attempt of %s: %w", t.ID, err)
	}
	if t.ApprovedAttempt < n {
		if d.auto {
			if err := d.approveLatest(ctx, t.ID); err != nil {
				return err
			}
		} else {
			reason := fmt.Sprintf("the approval is of attempt %d but the task has attempt %d; review it again", t.ApprovedAttempt, n)
			if err := d.Store.ClearApproval(ctx, t.ID, reason); err != nil {
				return err
			}
			d.logf("%s: approval cleared: %s", t.ID, reason)
			return nil
		}
	}
	po := d.Worker.PublishOptions(t.ID)
	po.Out = nil // the drain logs the publish itself
	r := publish.Republish(ctx, po, nil)
	pr, err := r.Result, r.Err
	if r.Outcome == publish.WaitingForParent {
		reason := WaitingReason(err)
		onto, _ := NeedsMove(err)
		d.res.Waiting = append(d.res.Waiting, Waiting{TaskID: t.ID, Reason: reason, MoveOnto: onto})
		if onto == "" || !d.CallerMoves {
			d.logf("%s: approved, %s", t.ID, reason)
		}
		// approveLatest above renewed a stale approval to the latest attempt.
		attempt := max(t.ApprovedAttempt, n)
		if _, err := d.Store.RecordApprovalWaiting(ctx, t.ID, attempt, reason, WaitsFor(err)...); err != nil {
			return fmt.Errorf("record why %s waits: %w", t.ID, err)
		}
		return nil
	}
	if reason, ok := publish.FlakyHeld(err); ok {
		d.Worker.ReportHeld(t.ID, reason)
		return nil
	}
	if r.Outcome != publish.Published {
		return d.Worker.Block(ctx, t.ID, fmt.Sprintf("publishing the approved task failed: %v", err))
	}
	if r.Empty {
		d.logf("%s: approved, landed without a pull request: no net change (empty)", t.ID)
		return nil
	}
	d.res.Published = append(d.res.Published, Published{TaskID: t.ID, Ref: pr.Ref, SHA: pr.SHA})
	d.logf("%s: published from the queue as %s at %s", t.ID, pr.Ref, strx.Short(pr.SHA))
	publish.PrintHookReport(d.Out, os.Stderr, pr)
	return nil
}

// alreadyPublished reports whether the branch of task id has a published commit that already
// holds everything on the branch (the same tree as its head), and that commit: publishing it
// again would only gate and push what is published.
func (d *drainer) alreadyPublished(ctx context.Context, id string) (string, bool, error) {
	br, err := d.Store.GetBranch(ctx, id)
	if err != nil {
		return "", false, fmt.Errorf("read the branch of %s: %w", id, err)
	}
	if br.PublishedSHA == "" || br.HeadSHA == "" {
		return "", false, nil
	}
	if br.PublishedSHA == br.HeadSHA {
		return br.PublishedSHA, true, nil
	}
	pub, err := gitx.TreeOf(ctx, d.Worker.Paths.Root, br.PublishedSHA)
	if err != nil {
		return "", false, nil // not readable here (fetched elsewhere): the publish decides
	}
	head, err := gitx.TreeOf(ctx, d.Worker.Paths.Root, br.HeadSHA)
	if err != nil {
		return "", false, fmt.Errorf("read the tree of %s at %s: %w", id, strx.Short(br.HeadSHA), err)
	}
	return br.PublishedSHA, pub == head, nil
}

func (d *drainer) logf(format string, a ...any) {
	if d.Out != nil {
		fmt.Fprintf(d.Out, format+"\n", a...)
	}
}

// WaitingReason says what a task refused by the dependency rule waits for, starting with
// "publishes", or with "lands" for a task with no net change.
func WaitingReason(err error) string {
	const unknown = "publishes when its dependencies are published or landed"
	var re *publish.RefusedError
	if !errors.As(err, &re) {
		return unknown
	}
	msg := re.Msg
	switch {
	case re.Parent == "" && strings.Contains(msg, "every other dependency must have landed"):
		switch deps := notLandedDeps(msg); len(deps) {
		case 0:
		case 1:
			return fmt.Sprintf("publishes when %s lands; run `mill sync` after merging it", deps[0])
		default:
			return fmt.Sprintf("publishes when %s land; run `mill sync` after merging them", strings.Join(deps, ", "))
		}
		return "publishes when its other dependencies land; run `mill sync` after merging them"
	case re.Parent == "":
		return unknown
	case strings.Contains(msg, "has no net change against"):
		return fmt.Sprintf("lands when %s lands: it has no net change", re.Parent)
	case re.RestackParent:
		return fmt.Sprintf("publishes after %s is restacked onto the base branch and published again (`mill sync` or `mill keep` restack it): %s lacks a landed dependency", re.Parent, re.Parent)
	case strings.Contains(msg, "its branch is still based on"):
		base := between(msg, "to move it onto ", " first")
		if base == "" {
			base = "the base branch"
		}
		return fmt.Sprintf("publishes when `mill sync` moves it onto %s", base)
	case re.Restack:
		return fmt.Sprintf("publishes after `mill sync` or `mill keep` restacks it onto %s", re.Parent)
	case strings.Contains(msg, "that are not published"):
		return fmt.Sprintf("publishes when %s publishes its new changes", re.Parent)
	case strings.Contains(msg, "publish it first"):
		return fmt.Sprintf("publishes when %s is published", re.Parent)
	case strings.Contains(msg, "land"):
		return fmt.Sprintf("publishes when %s lands; run `mill sync` after merging it", re.Parent)
	}
	return fmt.Sprintf("publishes when %s is published or lands", re.Parent)
}

// NeedsMove reports whether err is a refusal by the dependency rule only because a landed
// dependency's branch is still the task's base ("its branch is still based on ...; run `mill
// sync` to move it onto X first"), and returns X, the branch to move it onto.
func NeedsMove(err error) (base string, ok bool) {
	var re *publish.RefusedError
	if !errors.As(err, &re) || re.Parent == "" || re.RestackParent ||
		strings.Contains(re.Msg, "has no net change against") || !strings.Contains(re.Msg, "its branch is still based on") {
		return "", false
	}
	base = between(re.Msg, "to move it onto ", " first")
	return base, base != ""
}

// WaitsFor lists the tasks WaitingReason(err) names, whose publish or landing ends that reason;
// nil when it names none.
func WaitsFor(err error) []string {
	var re *publish.RefusedError
	if !errors.As(err, &re) {
		return nil
	}
	if re.Parent == "" {
		if strings.Contains(re.Msg, "every other dependency must have landed") {
			return notLandedDeps(re.Msg)
		}
		return nil
	}
	if !strings.Contains(WaitingReason(err), re.Parent) {
		return nil
	}
	return []string{re.Parent}
}

// notLandedDeps reads the dependencies a fan-in refusal lists as not landed ("..., but g/b is
// verified, g/c is published") and returns them, nil if there are none.
func notLandedDeps(msg string) []string {
	i := strings.LastIndex(msg, ", but ")
	if i < 0 {
		return nil
	}
	var deps []string
	for _, part := range strings.Split(msg[i+len(", but "):], ", ") {
		if id, _, ok := strings.Cut(part, " is "); ok && id != "" {
			deps = append(deps, id)
		}
	}
	return deps
}

// between returns the text of s between the first before and the next after, "" if absent.
func between(s, before, after string) string {
	_, rest, ok := strings.Cut(s, before)
	if !ok {
		return ""
	}
	v, _, ok := strings.Cut(rest, after)
	if !ok {
		return ""
	}
	return v
}
