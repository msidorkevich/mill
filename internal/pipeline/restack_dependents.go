package pipeline

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/restack/restore"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// RestackedDependentEvent is the kind of the event recording that a verified dependent was
// restacked onto its parent's new head after the parent was verified again.
const RestackedDependentEvent = "task-restacked"

// RestackGatePhase is the gate phase of a dependent the resolver changed while it was
// restacked: its log directory (runs/<id>/restack) and the mark on its task-gate event.
const RestackGatePhase = "restack"

// flakyHold is a gate that passed only on a re-run (publish.FlakyGateError): Hold holds the
// task for it from status from.
type flakyHold interface {
	error
	Hold(ctx context.Context, s *store.Store, from string) error
}

// restackDependents runs once task t is verified at br.HeadSHA for good; t is the task as it
// was when the run started. When t had been sent back by `mill review changes` after an
// earlier verification, its verified dependents (direct and transitive, fan-in tasks included)
// whose branches still hold t's old head are restacked onto the new one, oldest first in
// dependency order. The send-back is found in t's events, so it still counts when the run it
// started blocked and a retry verified the task. Their agents do not run unless a restack
// stops on conflicts, which go to the resolver. A dependent that cannot be restacked is left
// as it was with a logged reason; t's outcome never changes.
func (p *Pipeline) restackDependents(ctx context.Context, t store.Task, br store.Branch) {
	oldHead, err := p.restackDepsOldHead(ctx, t)
	if err != nil {
		p.logf("%s: its dependents were not restacked: reading its events failed: %v; run `mill keep` to restack them", t.ID, err)
		return
	}
	if oldHead == "" || oldHead == br.HeadSHA || br.HeadSHA == "" {
		return
	}
	deps, err := p.restackDepsOrdered(ctx, t)
	if err != nil {
		p.logf("%s: its dependents were not restacked: %v; run `mill keep` to restack them", t.ID, err)
		return
	}
	for _, d := range deps {
		if reason := p.restackDepsOne(ctx, t, d, oldHead, br.HeadSHA); reason != "" {
			p.logf("%s: not restacked onto %s after it was verified again: %s", d, t.ID, reason)
		}
	}
}

// restackDepsOldHead returns the head task t was verified at before `mill review changes`
// last sent it back, or "" when it was never sent back after a verification. The send-back is
// the latest pending task-status event marked sent_back. A send-back recorded before events
// carried the mark is found only while t is still marked sent back (t.SentBack): it is then
// t's latest change to pending, since a run that sets a task pending also ends.
func (p *Pipeline) restackDepsOldHead(ctx context.Context, t store.Task) (string, error) {
	evs, err := p.Store.TaskEvents(ctx, t.ID)
	if err != nil {
		return "", err
	}
	sentBack, lastPending := -1, -1
	for i, ev := range evs {
		if ev.Kind != "task-status" {
			continue
		}
		var d store.TaskStatusData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return "", fmt.Errorf("event %d: %w", ev.Seq, err)
		}
		if d.Status != store.TaskPending {
			continue
		}
		lastPending = i
		if d.SentBack {
			sentBack = i
		}
	}
	if t.SentBack && lastPending > sentBack {
		sentBack = lastPending
	}
	for i := sentBack - 1; i >= 0; i-- {
		if evs[i].Kind != "task-verdict" {
			continue
		}
		var d struct {
			Head    string `json:"head"`
			Verdict struct {
				Verdict string `json:"verdict"`
			} `json:"verdict"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", fmt.Errorf("event %d: %w", evs[i].Seq, err)
		}
		if d.Verdict.Verdict == "pass" && d.Head != "" {
			return d.Head, nil
		}
	}
	return "", nil
}

// restackDepsOrdered returns the tasks of t's goal that depend on t directly or transitively,
// each after its dependencies among them, in the goal's task order otherwise.
func (p *Pipeline) restackDepsOrdered(ctx context.Context, t store.Task) ([]string, error) {
	goalID, _ := store.SplitTaskID(t.ID)
	if goalID == "" {
		return nil, nil
	}
	tasks, err := p.Store.GoalTasks(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("list the tasks of goal %s: %w", goalID, err)
	}
	deps := map[string][]string{}
	for _, gt := range tasks {
		ds, err := p.Store.TaskDeps(ctx, gt.ID)
		if err != nil {
			return nil, fmt.Errorf("read the dependencies of %s: %w", gt.ID, err)
		}
		deps[gt.ID] = ds
	}
	// below reports whether id depends on t, directly or transitively.
	memo := map[string]bool{}
	var below func(id string, seen map[string]bool) bool
	below = func(id string, seen map[string]bool) bool {
		if v, ok := memo[id]; ok {
			return v
		}
		if seen[id] {
			return false
		}
		seen[id] = true
		res := false
		for _, d := range deps[id] {
			if d == t.ID || below(d, seen) {
				res = true
				break
			}
		}
		memo[id] = res
		return res
	}
	var rest []string
	for _, gt := range tasks {
		if gt.ID != t.ID && below(gt.ID, map[string]bool{}) {
			rest = append(rest, gt.ID)
		}
	}
	done := map[string]bool{t.ID: true}
	var out []string
	for len(rest) > 0 {
		var next []string
		for _, id := range rest {
			ready := true
			for _, d := range deps[id] {
				if memo[d] && !done[d] {
					ready = false
					break
				}
			}
			if ready {
				out = append(out, id)
				done[id] = true
			} else {
				next = append(next, id)
			}
		}
		if len(next) == len(rest) {
			return nil, fmt.Errorf("the dependencies of %s form a cycle", strings.Join(next, ", "))
		}
		rest = next
	}
	return out, nil
}

// restackDepsOne restacks dependent id of parent when it is verified and its branch holds
// oldHead but not newHead. It returns why a dependent that needed it was not restacked, or "".
func (p *Pipeline) restackDepsOne(ctx context.Context, parent store.Task, id, oldHead, newHead string) string {
	dt, err := p.Store.GetTask(ctx, id)
	if err != nil {
		return err.Error()
	}
	if dt.Status != store.TaskVerified {
		return ""
	}
	br, err := p.Store.GetBranch(ctx, id)
	if err != nil {
		return err.Error()
	}
	if br.HeadSHA == "" {
		return ""
	}
	root := p.Paths.Root
	hasOld, err := gitx.IsAncestor(ctx, root, oldHead, br.HeadSHA)
	if err != nil {
		return fmt.Sprintf("comparing its branch with %s's old head %s failed: %v", parent.ID, strx.ShortN(oldHead, 10), err)
	}
	if !hasOld {
		return ""
	}
	hasNew, err := gitx.IsAncestor(ctx, root, newHead, br.HeadSHA)
	if err != nil {
		return fmt.Sprintf("comparing its branch with %s's new head %s failed: %v", parent.ID, strx.ShortN(newHead, 10), err)
	}
	if hasNew {
		return ""
	}

	c := store.NewClaimer("run")
	err = p.Store.ClaimTasks(ctx, c, []string{id})
	var busy *store.BusyError
	if errors.As(err, &busy) {
		return fmt.Sprintf("it is busy (%s); `mill keep` restacks it later", busy.Doing)
	}
	if err != nil {
		return fmt.Sprintf("claiming it failed: %v", err)
	}
	reason := p.restackDepsClaimed(ctx, parent, id)
	if rerr := p.Store.ReleaseClaims(context.WithoutCancel(ctx), c, []string{id}); rerr != nil {
		p.logf("%s: releasing its claim after the restack failed: %v; `mill run` recovers it once this process exits", id, rerr)
	}
	return reason
}

// restackDepsClaimed restacks the claimed dependent id onto its dependencies as they are now,
// holding its worktree. It returns why it was left unchanged, or "".
func (p *Pipeline) restackDepsClaimed(ctx context.Context, parent store.Task, id string) string {
	// Read again under the claim: the task may have changed since it was looked at.
	dt, err := p.Store.GetTask(ctx, id)
	if err != nil {
		return err.Error()
	}
	if dt.Status != store.TaskVerified {
		return fmt.Sprintf("it is %s now, no longer verified", dt.Status)
	}
	br, err := p.Store.GetBranch(ctx, id)
	if err != nil {
		return err.Error()
	}
	tg, err := p.restackDepsTarget(ctx, dt)
	if err != nil {
		return err.Error()
	}
	if tg.Wait != "" {
		return tg.Wait
	}
	lctx, unlockWT, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		return fmt.Sprintf("its worktree %s could not be locked: %v", br.Worktree, err)
	}
	locked := true
	unlock := func() {
		if locked {
			locked = false
			unlockWT()
		}
	}
	defer unlock()
	if reason, err := restackDepsPreflight(lctx, br); err != nil || reason != "" {
		if err != nil {
			return err.Error()
		}
		return reason
	}

	var baseCommits []prompt.BaseCommit
	if br.HeadSHA != "" {
		if baseCommits, err = commitsBetween(lctx, p.Paths.Root, br.HeadSHA, tg.BaseSHA); err != nil {
			return fmt.Sprintf("listing the commits it is restacked onto failed: %v", err)
		}
	}
	// failed carries why the resolver could not resolve a stop out of fanin.Restack.
	var failed string
	resolver := func(ctx context.Context, stop fanin.Stop) error {
		p.logf("%s: restack stopped %s on conflicts in %s; running the resolver", id, stop.Step, strings.Join(stop.Files, ", "))
		if failed, _ = p.restackDepsResolve(ctx, dt, br.Worktree, stop, baseCommits); failed != "" {
			return errors.New(failed)
		}
		return nil
	}
	fr, err := fanin.Restack(lctx, fanin.Options{Branch: br, Target: tg, Resolve: resolver})
	var ce *fanin.ConflictError
	switch {
	case errors.As(err, &ce) && failed != "":
		return fmt.Sprintf("%s conflicts in %s and the resolver could not resolve them (%s); the branch is unchanged", ce.Step, strings.Join(ce.Files, ", "), failed)
	case errors.As(err, &ce):
		return fmt.Sprintf("%s; the branch is unchanged", err)
	case err != nil:
		return fmt.Sprintf("the restack failed: %v", err)
	}

	old := br
	br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, fr.StartSHA, fr.Head
	if err := p.Store.SetBranchHead(ctx, br); err != nil {
		return fmt.Sprintf("restacked to %s but recording the new head failed: %v; run `mill task rebase %s`", strx.ShortN(fr.Head, 10), err, id)
	}
	by := "none"
	switch {
	case fr.Resolved:
		by = "agent"
	case fr.Rerere > 0:
		by = "rerere"
	}
	var held flakyHold
	if fr.Resolved {
		// The agent changed code: the gate and the verifier check it, without the lock.
		unlock()
		f, flaky := p.restackDepsCheck(ctx, dt, br)
		if f != nil {
			return p.restackDepsUndo(ctx, parent, dt, old, tg, *f)
		}
		held = flaky
	}
	goalID, _ := store.SplitTaskID(id)
	data := map[string]string{"onto": tg.Onto, "onto_sha": tg.BaseSHA, "old_start": old.StartSHA, "old_head": old.HeadSHA,
		"new_start": fr.StartSHA, "new_head": fr.Head, "resolved_by": by, "after_verified": parent.ID}
	if _, err := p.Store.AppendEvent(ctx, RestackedDependentEvent, goalID, id, data); err != nil {
		p.logf("%s: restacked to %s but recording the event failed: %v", id, strx.ShortN(fr.Head, 10), err)
	}
	p.logf("%s restacked onto %s (%s) after it was verified again", id, parent.ID, strx.ShortN(tg.BaseSHA, 10))
	switch {
	case held != nil:
		// The restack stands; only its flaky gate holds the task.
		if err := held.Hold(ctx, p.Store, dt.Status); err != nil {
			p.logf("%s: holding it for its flaky gate failed: %v; run `mill keep` to check it again", id, err)
		} else {
			p.logf("%s: held for its flaky gate: %v", id, held)
		}
	case fr.Resolved:
		if err := p.Store.SetBranchGate(ctx, id, br.HeadSHA); err != nil {
			p.logf("%s: recording its gate pass at %s failed: %v; the next publish runs the gate again", id, strx.ShortN(br.HeadSHA, 10), err)
		}
	}
	return ""
}

// restackDepsFailure is a failed step of the check of a restack the resolver changed.
type restackDepsFailure struct {
	step, detail string
	budgetRef    string // the task or goal whose budget stopped the step, when a budget did
}

// restackDepsCheck runs the gate of dependent dt at br's head (its new, recorded head), then
// the verifier, as restack checks a resolution. It returns the failed step, or a flaky gate
// that holds the task when the verifier passed. A check that cannot run fails.
func (p *Pipeline) restackDepsCheck(ctx context.Context, dt store.Task, br store.Branch) (*restackDepsFailure, flakyHold) {
	if p.RestackGate == nil {
		return &restackDepsFailure{step: "the gate", detail: "no gate is set up to check the resolution"}, nil
	}
	var flaky flakyHold
	g, err := p.RestackGate(ctx, p, dt, br, RestackGatePhase)
	if err != nil && !errors.As(err, &flaky) {
		return &restackDepsFailure{step: "the gate", detail: err.Error()}, nil
	}
	if flaky == nil && !g.Passed {
		return &restackDepsFailure{step: "the gate", detail: "it failed after the resolution: " + restackDepsFailedCommands(g)}, nil
	}
	v, stop, err := p.VerifyHead(WithAttemptOrigin(ctx, store.OriginResolve), dt.ID)
	switch {
	case err != nil:
		return &restackDepsFailure{step: "the verifier", detail: err.Error()}, nil
	case stop.Reason != "":
		return &restackDepsFailure{step: "the verifier", detail: "it stopped: " + stop.Reason, budgetRef: stop.BudgetRef}, nil
	case v.Verdict != "pass":
		return &restackDepsFailure{step: "the verifier", detail: fmt.Sprintf("verdict %s: %s", v.Verdict, strx.OneLine(v.Summary))}, nil
	}
	return nil, flaky
}

// restackDepsFailedCommands names the failed commands of gate g, or its reason when none ran.
func restackDepsFailedCommands(g gate.Result) string {
	var failed []string
	for _, c := range g.Commands {
		if !c.Passed() && !c.Skipped {
			failed = append(failed, fmt.Sprintf("`%s` (exit %d)", c.Cmd, c.Exit))
		}
	}
	if len(failed) == 0 {
		return strx.OneLine(g.Reason)
	}
	return strings.Join(failed, ", ")
}

// restackDepsUndo puts dependent dt's branch back at old (in git and the store) after step f
// of the check of its restack onto tg failed, and blocks it as a restack block, recording
// the budget that clears it when one stopped the check. It returns why the dependent was not
// restacked, which the caller logs.
func (p *Pipeline) restackDepsUndo(ctx context.Context, parent, dt store.Task, old store.Branch, tg fanin.Target, f restackDepsFailure) string {
	if err := restore.Worktree(context.WithoutCancel(ctx), old, restore.Options{Store: p.Store}); err != nil {
		return fmt.Sprintf("the restack failed its check at %s (%s) and putting the branch back at %s failed: %v; reset %s to %s by hand and run `mill task rebase %s`",
			f.step, f.detail, strx.ShortN(old.HeadSHA, 10), err, old.Name, strx.ShortN(old.HeadSHA, 10), dt.ID)
	}
	reason := fmt.Sprintf("run: restacking onto %s (%s) after it was verified again failed at %s: %s; the branch is unchanged; run `mill keep` or `mill run --retry-blocked` to try again",
		parent.ID, strx.ShortN(tg.BaseSHA, 10), f.step, f.detail)
	if err := p.Store.BlockRestack(context.WithoutCancel(ctx), dt.ID, dt.Status, reason); err != nil {
		return fmt.Sprintf("%s; blocking it failed: %v", reason, err)
	}
	if f.budgetRef != "" {
		if err := p.recordBlockClear(ctx, dt.ID, Outcome{budgetRef: f.budgetRef}); err != nil {
			return fmt.Sprintf("it is blocked: %s; %v", reason, err)
		}
	}
	return "it is blocked: " + reason
}

// restackDepsTarget works out what dependent dt is restacked onto: fanin.Plan for a fan-in
// task, else the current head of its one dependency.
func (p *Pipeline) restackDepsTarget(ctx context.Context, dt store.Task) (fanin.Target, error) {
	deps, err := p.Store.TaskDeps(ctx, dt.ID)
	if err != nil {
		return fanin.Target{}, err
	}
	if len(deps) > 1 {
		return fanin.Plan(ctx, p.Store, p.Cfg, p.Paths.Root, dt)
	}
	if len(deps) == 0 {
		return fanin.Target{Wait: "it has no dependency"}, nil
	}
	pt, err := p.Store.GetTask(ctx, deps[0])
	if err != nil {
		return fanin.Target{}, err
	}
	if !store.Done(pt.Status) || pt.Status == store.TaskLanded {
		return fanin.Target{Wait: fmt.Sprintf("its dependency %s is %s", pt.ID, pt.Status)}, nil
	}
	pb, err := p.Store.GetBranch(ctx, pt.ID)
	if err != nil {
		return fanin.Target{}, fmt.Errorf("dependency %s has no branch: %w", pt.ID, err)
	}
	if pb.HeadSHA == "" {
		return fanin.Target{Wait: fmt.Sprintf("its dependency %s has no recorded head commit", pt.ID)}, nil
	}
	parent := fanin.Parent{ID: pt.ID, Branch: pb.Name, Head: pb.HeadSHA, Deepest: true}
	return fanin.Target{Parents: []fanin.Parent{parent}, Onto: pb.Name, Base: pb.Name, BaseSHA: pb.HeadSHA}, nil
}

// restackDepsPreflight checks that br's worktree can be restacked without blocking the task:
// it has a starting point and is a clean checkout of the branch at the recorded head. It
// returns why not, or "".
func restackDepsPreflight(ctx context.Context, br store.Branch) (string, error) {
	if br.StartSHA == "" && br.BaseSHA == "" {
		return "its branch has no recorded starting point, so its own commits cannot be told apart", nil
	}
	if !gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
		return fmt.Sprintf("worktree %s is not a checkout of %s", br.Worktree, br.Name), nil
	}
	dirty, err := gitx.HasChanges(ctx, br.Worktree)
	if err != nil {
		return "", fmt.Errorf("checking worktree %s for changes failed: %w", br.Worktree, err)
	}
	if dirty {
		return fmt.Sprintf("worktree %s has uncommitted changes; commit or discard them, then run `mill keep`", br.Worktree), nil
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return "", fmt.Errorf("reading the head of %s failed: %w", br.Worktree, err)
	}
	if head != br.HeadSHA {
		return fmt.Sprintf("branch %s is at %s but mill recorded head %s", br.Name, strx.ShortN(head, 10), strx.ShortN(br.HeadSHA, 10)), nil
	}
	return "", nil
}

// restackDepsResolve runs the resolver on the conflicts of stop in worktree wt of task t. It
// returns why they are not resolved, or "", and the task or goal whose budget does not cover
// the resolver, when that is why.
func (p *Pipeline) restackDepsResolve(ctx context.Context, t store.Task, wt string, stop fanin.Stop, baseCommits []prompt.BaseCommit) (why, budgetRef string) {
	in := prompt.ResolverInput{Task: t.Spec, BaseCommits: baseCommits, Onto: stop.Onto,
		NarrowCheck: p.Cfg.NarrowCheck, VerifyHint: p.Cfg.VerifyHint}
	for _, f := range stop.Files {
		h, err := gitx.ConflictHunks(ctx, wt, f)
		if err != nil {
			return "reading the conflicts failed: " + err.Error(), ""
		}
		in.Conflicts = append(in.Conflicts, prompt.ConflictFile{Path: f, Hunks: h})
	}
	out, err := p.Resolve(ctx, t.ID, in, wt)
	if err != nil {
		return "the resolver failed: " + err.Error(), ""
	}
	if out.Stop != "" {
		return "the resolver stopped: " + out.Stop, out.BudgetRef
	}
	if out.Reason != "" {
		return out.Reason, ""
	}
	left, err := gitx.HasConflictMarkers(ctx, wt, stop.Files)
	if err != nil {
		return "checking the resolution failed: " + err.Error(), ""
	}
	if len(left) > 0 {
		return "conflict markers are left in " + strings.Join(left, ", "), ""
	}
	return "", ""
}
