// Package taskmove moves a task's own commits onto its current base: the base branch, the
// branch of an unlanded dependency, or a fan-in of several. `mill task rebase`, retries and
// task edits share it.
package taskmove

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/restack"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Result describes what Move did to a task's branch.
type Result struct {
	Onto     string // the branch the task was moved onto (its base or a dependency's branch)
	OntoSHA  string // the commit of Onto the task was moved onto
	Branch   string // the task's branch
	Worktree string // the task's worktree
	OldStart string
	NewStart string
	OldHead  string
	NewHead  string
	// Merged lists the dependencies merged into the new starting point of a fan-in task.
	Merged []string
	// UpToDate is set when the branch already contained its base: nothing changed.
	UpToDate bool
	// Restacked is set for a task with several dependencies (a fan-in restack).
	Restacked bool
	// ConflictFiles and ConflictStep are set when the move conflicted; the branch is unchanged.
	ConflictFiles []string
	ConflictStep  string
	// Resolved is set when the resolver agent resolved a conflict of the move.
	Resolved bool
}

// Resolver lets Move resolve a conflict of a linear move with the resolver agent
// (restack.Move), checked by the publish gate at the new head and the verifier.
type Resolver struct {
	Pipeline *pipeline.Pipeline
	Out      io.Writer
	Who      string // prefixes the reasons the move blocks the task with
	// TryAgent, when set, is asked for an agent slot before the resolver starts on a conflict;
	// the returned release frees it. Without a free slot the task is left as it is and the move
	// returns ErrNoAgentSlot. A nil TryAgent always grants a slot.
	TryAgent func(taskID string) (release func(), ok bool)
}

// ErrNoAgentSlot reports a conflicting move left undone because no agent slot was free to run
// the resolver.
var ErrNoAgentSlot = errors.New("no agent slot is free (max_parallel)")

// BlockedError reports that a move with the resolver failed: the branch is unchanged and
// the task was blocked with Reason, or, with SentBack, sent back to its implementer (the
// verifier rejected the resolution) and left pending: the caller does not block it.
type BlockedError struct {
	Task     string
	Reason   string
	SentBack bool
	// BudgetRef is the task or goal whose budget did not cover the resolver or the verifier,
	// when that is why: it is recorded as what clears the block.
	BudgetRef string
}

func (e *BlockedError) Error() string { return e.Reason }

// ConflictError reports that moving a task onto its base conflicted. The move was
// aborted and the branch is unchanged.
type ConflictError struct {
	Task  string
	Onto  string
	Files []string
	// Step is the fan-in restack step that conflicted; empty for a plain rebase.
	Step string
}

func (e *ConflictError) Error() string {
	at := ""
	if e.Step != "" {
		at = " at " + e.Step
	}
	return fmt.Sprintf("moving %s onto %s conflicts%s in %s; the move was aborted and the branch is unchanged", e.Task, e.Onto, at, strings.Join(e.Files, ", "))
}

// NotReadyError reports that a task cannot be moved because a dependency is not
// verified, published or landed yet.
type NotReadyError struct {
	Task string
	msg  string
}

func (e *NotReadyError) Error() string { return e.msg }

// Move moves task t's own commits onto its current base: the current tip of the base branch
// (fetched when a remote is configured) for a task whose dependencies are all landed or that
// has none, its dependency's branch for one dependency that is not landed, and a restack onto
// its dependencies (fanin.Plan and fanin.Restack) for several. It records the new branch state
// and appends a task-rebased event. A conflict returns a *ConflictError and leaves the branch
// unchanged; a dependency that is not done returns a *NotReadyError. The caller holds the
// task's claim and checks its status.
//
// With rv set, a conflict is resolved instead (MoveResolving for a linear move, Restack for a
// fan-in restack): a move that fails blocks the task and returns a *BlockedError, and one that
// finds no agent slot returns ErrNoAgentSlot.
func Move(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, rv *Resolver) (Result, error) {
	id := t.ID
	var mr Result
	br, err := s.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return mr, fmt.Errorf("task %s has no branch yet, so there is nothing to rebase; run it first", id)
	}
	if err != nil {
		return mr, err
	}
	mr.Branch, mr.Worktree = br.Name, br.Worktree
	oldStart := br.StartSHA
	if oldStart == "" {
		oldStart = br.BaseSHA
	}
	if oldStart == "" {
		return mr, fmt.Errorf("task %s has no recorded starting point; cannot tell which commits are its own", id)
	}
	mr.OldStart = oldStart

	// Hold the worktree from the checks through the rebase. A worktree that is not a checkout
	// of the branch is left unlocked so that CheckWorktree reports it.
	lctx, unlock, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		if ctx.Err() != nil || gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
			return mr, fmt.Errorf("task %s: %w; wait for the step using it to finish, then rebase again", id, err)
		}
		lctx, unlock = ctx, func() {}
	}
	defer unlock()
	octx := ctx
	ctx = lctx

	deps, err := s.TaskDeps(ctx, id)
	if err != nil {
		return mr, err
	}
	allLanded := true
	var depTasks []store.Task
	for _, d := range deps {
		dt, err := s.GetTask(ctx, d)
		if err != nil {
			return mr, err
		}
		depTasks = append(depTasks, dt)
		allLanded = allLanded && dt.Status == store.TaskLanded
	}
	switch {
	case allLanded:
		// No dependency left that is not on the base branch: move onto its current tip.
		mr.Onto = cfg.BaseBranch
		if mr.OntoSHA, err = CurrentBaseTip(ctx, cfg, paths.Root); err != nil {
			return mr, err
		}
		// restack.Move records the base branch (Target.Landed): the branch is no longer stacked
		// on a dependency.
	case len(deps) == 1:
		dt := depTasks[0]
		if !store.Done(dt.Status) {
			return mr, &NotReadyError{Task: id, msg: fmt.Sprintf("dependency %s is %s, not verified, published or landed; run it first", deps[0], dt.Status)}
		}
		db, err := s.GetBranch(ctx, deps[0])
		noRow := errors.Is(err, store.ErrNotFound)
		if err != nil && !noRow {
			return mr, fmt.Errorf("dependency %s is %s but reading its branch failed: %w", deps[0], dt.Status, err)
		}
		if noRow {
			return mr, fmt.Errorf("dependency %s is %s but has no branch: %w", deps[0], dt.Status, err)
		}
		mr.Onto = db.Name
		if mr.OntoSHA, err = gitx.RevParse(ctx, paths.Root, db.Name); err != nil {
			return mr, fmt.Errorf("dependency branch %q: %w", db.Name, err)
		}
	default:
		mr.Restacked = true
		// Restack holds the worktree itself, and runs the gate and the verifier without it.
		unlock()
		return Restack(octx, s, cfg, paths, t, br, mr, rv)
	}

	if err := CheckWorktree(ctx, br); err != nil {
		return mr, err
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return mr, err
	}
	mr.OldHead = head
	upToDate, err := gitx.IsAncestor(ctx, br.Worktree, mr.OntoSHA, head)
	if err != nil {
		return mr, err
	}
	if upToDate {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, oldStart, head
		return mr, nil
	}
	if rv != nil {
		// restack.Move holds the worktree itself, and runs the gate and the verifier without it.
		unlock()
		return MoveResolving(octx, s, cfg, paths, rv, t, br, mr, allLanded)
	}

	if head != br.HeadSHA {
		return mr, fmt.Errorf("branch %s is at %s but mill recorded head %s; reset it to the recorded head before rebasing", br.Name, strx.ShortN(head, 10), strx.ShortN(br.HeadSHA, 10))
	}
	// restack.Move holds the worktree itself.
	unlock()
	o := restack.Options{
		Store: s, Cfg: cfg, ReturnConflict: true,
		Claims: &claimwork.Worker{Store: s, Cfg: cfg, Paths: paths, MaxParallelGates: cfg.MaxParallelGates,
			Who: "task rebase", Verb: "rebased"},
	}
	res, err := restack.Move(octx, o, t, br, restack.Target{Onto: mr.Onto, OntoSHA: mr.OntoSHA, Landed: allLanded})
	if err != nil {
		return mr, err
	}
	if len(res.Conflict) > 0 {
		mr.ConflictFiles = res.Conflict
		return mr, &ConflictError{Task: id, Onto: mr.Onto, Files: res.Conflict}
	}
	if res.Conflict != nil {
		// A step failed without conflicting files (an index.lock, the squash, starting the
		// rebase): the reason says which. The task is not blocked, so drop the advice for one.
		reason := strings.TrimSuffix(res.Reason, "; run `mill keep` or `mill run --retry-blocked` to try again")
		return mr, fmt.Errorf("%s; the task is not blocked: fix the problem and run `mill task rebase %s` again", reason, id)
	}
	if res.Blocked {
		// Only a failed preflight blocks a move that returns its conflicts.
		return mr, &BlockedError{Task: id, Reason: res.Reason}
	}
	if res.UpToDate {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, oldStart, head
		return mr, nil
	}
	mr.NewStart, mr.NewHead = res.New.StartSHA, res.New.HeadSHA
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-rebased", goalID, id, map[string]any{"old_start": oldStart, "new_start": mr.NewStart}); err != nil {
		return mr, err
	}
	return mr, nil
}

// MoveResolving moves task t's branch br onto mr.OntoSHA with restack.Move: a conflict runs the
// resolver once, and a resolution must pass the publish gate at the new head and the verifier.
// It records the branch as a plain rebase does and appends a task-rebased event. A failed move
// leaves the branch unchanged, blocks the task and returns a *BlockedError; a task that was
// not blocked by a restack is blocked plainly, so that sync never restores it. A resolution
// the verifier rejects sends the task back to its implementer instead (restack.Result.SentBack):
// the task is left pending and the *BlockedError says so. Without a free
// agent slot (Resolver.TryAgent) a conflicting move changes nothing and returns
// ErrNoAgentSlot. It is the
// conflict-resolving step of Move, which fills mr; call Move instead.
func MoveResolving(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, rv *Resolver, t store.Task, br store.Branch, mr Result, landed bool) (Result, error) {
	id := t.ID
	restackBlocked := claimwork.RestackBlocked(t)
	mt := t
	if !restackBlocked {
		// restack.Move blocks a failed move as a restack block, recording the task's status,
		// which must be verified or published; the plain block below replaces it.
		mt.Status = store.TaskVerified
	}
	o := resolveOptions(s, cfg, paths, rv)
	res, noSlot, err := restack.MoveWithSlot(ctx, o, mt, br, restack.Target{Onto: mr.Onto, OntoSHA: mr.OntoSHA, Landed: landed}, rv.TryAgent)
	if err != nil {
		return mr, err
	}
	if noSlot {
		mr.ConflictFiles = res.Conflict
		return mr, fmt.Errorf("moving %s onto %s needs the resolver, but %w; the task is unchanged, move it again when a slot is free", id, mr.Onto, ErrNoAgentSlot)
	}
	if res.Blocked {
		// A send-back (the verifier rejected the resolution) left the task pending with the
		// verifier's findings: it is not blocked again.
		if !restackBlocked && !res.SentBack {
			now, err := s.GetTask(ctx, id)
			if err != nil {
				return mr, err
			}
			if now.RestackBlockedFrom != "" {
				if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, "", res.Reason); err != nil {
					return mr, fmt.Errorf("block %s (%s): %w", id, res.Reason, err)
				}
			}
		}
		return mr, &BlockedError{Task: id, Reason: res.Reason, SentBack: res.SentBack, BudgetRef: res.BudgetRef}
	}
	if res.UpToDate {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, mr.OldStart, mr.OldHead
		return mr, nil
	}
	mr.NewStart, mr.NewHead, mr.Resolved = res.New.StartSHA, res.New.HeadSHA, res.Agent
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-rebased", goalID, id, map[string]any{"old_start": mr.OldStart, "new_start": mr.NewStart}); err != nil {
		return mr, err
	}
	return mr, nil
}

// resolveOptions are the restack options of a move with the resolver rv: resolutions are
// checked by the publish gate at the new head (phase "rebase") and the verifier.
func resolveOptions(s *store.Store, cfg config.Config, paths project.Paths, rv *Resolver) restack.Options {
	return restack.Options{
		Pipeline: rv.Pipeline, Store: s, Cfg: cfg, Origin: store.OriginResolve, Verify: true,
		Claims: &claimwork.Worker{Store: s, Out: rv.Out, Cfg: cfg, Paths: paths, Host: rv.Pipeline.Host,
			MaxParallelGates: cfg.MaxParallelGates, Who: rv.Who, Verb: "rebased"},
		Gate: func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error) {
			po := publish.Options{Store: s, Cfg: cfg, Paths: paths, Host: rv.Pipeline.Host, TaskID: t.ID, Out: rv.Out,
				MaxParallelGates: cfg.MaxParallelGates}
			return publish.GateAtHead(ctx, po, t, br, "rebase")
		},
	}
}

// CurrentBaseTip fetches the remote, when one is configured in git, and returns the tip of
// the base branch that holds landed work (see LandedBaseTip).
func CurrentBaseTip(ctx context.Context, cfg config.Config, root string) (string, error) {
	if cfg.Remote != "" {
		if _, err := gitx.RemoteURL(ctx, root, cfg.Remote); err == nil {
			if err := gitx.Fetch(ctx, root, cfg.Remote); err != nil {
				return "", fmt.Errorf("fetch %s: %w; check that remote %q is reachable, then rebase again", cfg.Remote, err, cfg.Remote)
			}
		}
	}
	return LandedBaseTip(ctx, cfg, root)
}

// LandedBaseTip returns the commit of the base branch that holds landed work: the remote
// tracking ref, or the local base branch when no remote is configured (as fanin does).
func LandedBaseTip(ctx context.Context, cfg config.Config, root string) (string, error) {
	ref := "refs/heads/" + cfg.BaseBranch
	if cfg.Remote != "" {
		if _, err := gitx.RemoteURL(ctx, root, cfg.Remote); err == nil {
			ref = "refs/remotes/" + cfg.Remote + "/" + cfg.BaseBranch
		}
	}
	tip, err := gitx.RevParse(ctx, root, ref)
	if err != nil {
		return "", fmt.Errorf("base branch %q: resolve %s: %w; fetch or restore it, then rebase again", cfg.BaseBranch, ref, err)
	}
	return tip, nil
}

// Restack moves a task with several dependencies: it resets the branch to its deepest
// dependency (or the remote base branch when that one landed), merges the other dependencies
// that have not landed and replays the task's own commits, reusing rerere's recorded
// resolutions. Without rv a conflict aborts, leaves the branch unchanged and returns a
// *ConflictError. With rv the resolver resolves it (pipeline.FanInResolver), asking
// rv.TryAgent for a slot first: without one the task and branch are unchanged and it returns
// ErrNoAgentSlot. A resolution is checked as MoveResolving checks one (restack.Check); a
// failed resolution or check restores the branch and blocks the task with a *BlockedError, and
// a resolution the verifier rejects sends the task back to its implementer. It is the fan-in
// step of Move, which fills mr; call Move instead.
func Restack(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, br store.Branch, mr Result, rv *Resolver) (_ Result, err error) {
	id := t.ID
	root := paths.Root
	// Hold the worktree from the checks through the restack, as Move does.
	lctx, unlock, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		if ctx.Err() != nil || gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
			return mr, fmt.Errorf("task %s: %w; wait for the step using it to finish, then rebase again", id, err)
		}
		lctx, unlock = ctx, func() {}
	}
	defer unlock()
	tg, err := fanin.Plan(lctx, s, cfg, root, t)
	if err != nil {
		return mr, err
	}
	if tg.Wait != "" {
		return mr, &NotReadyError{Task: id, msg: fmt.Sprintf("task %s cannot be rebased yet: %s; run it first", id, tg.Wait)}
	}
	// Like a task with one dependency, use the dependencies' branches as they are in git.
	for i, p := range tg.Parents {
		if p.Landed {
			continue
		}
		tip, err := gitx.RevParse(lctx, root, p.Branch)
		if err != nil {
			return mr, fmt.Errorf("dependency branch %q: %w", p.Branch, err)
		}
		tg.Parents[i].Head = tip
		if i == 0 {
			tg.BaseSHA = tip
		}
	}
	mr.Onto, mr.OntoSHA = tg.Onto, tg.BaseSHA

	if err := CheckWorktree(lctx, br); err != nil {
		return mr, err
	}
	head, err := gitx.RevParse(lctx, br.Worktree, "HEAD")
	if err != nil {
		return mr, err
	}
	if head != br.HeadSHA {
		return mr, fmt.Errorf("branch %s is at %s but mill recorded head %s; reset it to the recorded head before rebasing", br.Name, strx.ShortN(head, 10), strx.ShortN(br.HeadSHA, 10))
	}
	mr.OldHead = head
	moved, err := tg.Moved(lctx, root, br)
	if err != nil {
		return mr, err
	}
	if !moved {
		mr.UpToDate, mr.NewStart, mr.NewHead = true, mr.OldStart, head
		return mr, nil
	}

	// The fan-in restack does not go through restack.Move, so it names its move phase itself.
	defer func() {
		if perr := s.SetMovePhase(context.WithoutCancel(ctx), id, "", ""); perr != nil {
			err = errors.Join(err, fmt.Errorf("%s: clear the move phase on its claim: %w", id, perr))
		}
	}()
	if err := s.SetMovePhase(lctx, id, store.MovePhaseRebasing(tg.Onto), ""); err != nil {
		return mr, fmt.Errorf("%s: record the move phase on its claim: %w", id, err)
	}
	fo := fanin.Options{Branch: br, Target: tg}
	var fr fanin.Result
	var ce *fanin.ConflictError
	resolve := rv != nil && rv.TryAgent == nil
	if !resolve {
		// Without the resolver first: rerere may resolve every stop, and then no agent slot is
		// needed.
		fr, err = fanin.Restack(lctx, fo)
		if rv != nil && errors.As(err, &ce) {
			release, ok := rv.TryAgent(id)
			if !ok {
				mr.ConflictFiles, mr.ConflictStep = ce.Files, ce.Step
				return mr, fmt.Errorf("restacking %s onto %s needs the resolver (%s conflicts in %s), but %w; the task is unchanged, move it again when a slot is free",
					id, tg.Onto, ce.Step, strings.Join(ce.Files, ", "), ErrNoAgentSlot)
			}
			// Released once the resolver, the gate and the verifier ended.
			defer release()
			resolve = true
		}
	}
	if resolve {
		bc, berr := faninBaseCommits(lctx, root, br, tg)
		if berr != nil {
			return mr, berr
		}
		fo.Resolve = rv.Pipeline.FanInResolver(t, br.Worktree, bc, store.OriginResolve)
		fr, err = fanin.Restack(lctx, fo)
	}
	if errors.As(err, &ce) {
		mr.ConflictFiles, mr.ConflictStep = ce.Files, ce.Step
		if rv == nil {
			return mr, &ConflictError{Task: id, Onto: tg.Onto, Files: ce.Files, Step: ce.Step}
		}
		var budgetRef string
		var re *pipeline.FanInResolveError
		if errors.As(ce.Err, &re) {
			budgetRef = re.BudgetRef
		}
		detail := "conflicts the resolver did not resolve"
		if ce.Err != nil {
			detail = ce.Err.Error()
		}
		return mr, blockFanIn(ctx, s, cfg, paths, rv, t, tg, restack.Failure{Step: "the resolver (" + ce.Step + ")", Files: ce.Files, Detail: detail, BudgetRef: budgetRef})
	}
	if err != nil {
		return mr, err
	}

	old := br
	br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, fr.StartSHA, fr.Head
	if err := s.SaveBranch(lctx, br); err != nil {
		return mr, fmt.Errorf("the branch was restacked to %s but recording it failed: %w; run `git reset --hard %s` in %s, or record the new head", strx.ShortN(fr.Head, 10), err, head, br.Worktree)
	}
	if fr.Resolved {
		// The resolver changed code: the gate and the verifier check it, without the move's lock.
		unlock()
		if err := checkFanIn(ctx, s, cfg, paths, rv, t, old, br, tg); err != nil {
			return mr, err
		}
		mr.Resolved = true
	}
	mr.NewStart, mr.NewHead, mr.Merged = fr.StartSHA, fr.Head, fr.Merged
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-rebased", goalID, id, map[string]any{"old_start": mr.OldStart, "new_start": fr.StartSHA, "onto": tg.Onto, "merged": fr.Merged}); err != nil {
		return mr, err
	}
	return mr, nil
}

// faninBaseCommits summarises, for the resolver's prompt, the commits of the restack's new
// tips (its base and the dependencies it merges) that br's old base lacks.
func faninBaseCommits(ctx context.Context, root string, br store.Branch, tg fanin.Target) ([]prompt.BaseCommit, error) {
	from := br.BaseSHA
	if from == "" {
		from = br.StartSHA
	}
	tips := []string{tg.BaseSHA}
	for _, p := range tg.Merges() {
		tips = append(tips, p.Head)
	}
	var out []prompt.BaseCommit
	seen := map[string]bool{}
	for _, tip := range tips {
		sums, err := gitx.CommitSummaries(ctx, root, from, tip)
		if err != nil {
			return nil, fmt.Errorf("%s: read the commits between %s and %s for the resolver: %w", br.TaskID, strx.Short(from), strx.Short(tip), err)
		}
		for _, c := range sums {
			if !seen[c.SHA] {
				seen[c.SHA] = true
				out = append(out, prompt.BaseCommit{SHA: c.SHA, Subject: c.Subject, Trailers: strings.Join(c.Trailers, "\n")})
			}
		}
	}
	return out, nil
}

// checkFanIn checks the resolved restack of task t from old to br (recorded) with restack.Check.
// A failed check restores old and blocks the task, or sends it back when the verifier rejected
// the resolution, and returns a *BlockedError; a flaky gate holds the task, leaving the
// resolution, and returns a *BlockedError too. A pass records the gate at br's head.
func checkFanIn(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, rv *Resolver, t store.Task, old, br store.Branch, tg fanin.Target) error {
	o := resolveOptions(s, cfg, paths, rv)
	mt := moveTask(t)
	f, flaky, err := restack.Check(ctx, o, mt, br)
	if err != nil {
		return err
	}
	if f != nil {
		if err := restack.Restore(ctx, s, old); err != nil {
			return fmt.Errorf("%s: the resolution onto %s failed its check (%s: %s) and the branch could not be restored: %w", t.ID, tg.Onto, f.Step, f.Detail, err)
		}
		if f.Rejected != nil {
			res, err := restack.SendBack(ctx, o, mt, restack.Target{Onto: tg.Onto, OntoSHA: tg.BaseSHA}, *f.Rejected, restack.Result{})
			if err != nil {
				return err
			}
			return &BlockedError{Task: t.ID, Reason: res.Reason, SentBack: true}
		}
		return blockFanIn(ctx, s, cfg, paths, rv, t, tg, *f)
	}
	if flaky != nil {
		// The resolution stands; only its flaky gate holds the task.
		if err := o.Claims.Hold(ctx, mt, flaky); err != nil {
			return err
		}
		return &BlockedError{Task: t.ID, Reason: flaky.Reason}
	}
	if err := s.SetBranchGate(ctx, br.TaskID, br.HeadSHA); err != nil {
		return fmt.Errorf("record the gate result of %s at %s: %w", t.ID, strx.Short(br.HeadSHA), err)
	}
	return nil
}

// moveTask is t as restack records a block or a hold of it: a task that a restack did not
// block counts as verified.
func moveTask(t store.Task) store.Task {
	if !claimwork.RestackBlocked(t) {
		t.Status = store.TaskVerified
	}
	return t
}

// blockFanIn blocks task t because step f of its restack onto tg failed (the branch is already
// unchanged) and returns the *BlockedError. A task a restack had blocked stays a restack block;
// any other is blocked plainly, as MoveResolving blocks it. The budget that stopped f, if one
// did, is recorded as what clears the block.
func blockFanIn(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, rv *Resolver, t store.Task, tg fanin.Target, f restack.Failure) error {
	who := rv.Who
	if who == "" {
		who = "task rebase"
	}
	where := ""
	if len(f.Files) > 0 {
		where = " in " + strings.Join(f.Files, ", ")
	}
	reason := fmt.Sprintf("%s: restacking fan-in task onto %s (%s) failed at %s%s: %s; the branch is unchanged; run `mill keep` or `mill run --retry-blocked` to try again",
		who, tg.Onto, strx.Short(tg.BaseSHA), f.Step, where, f.Detail)
	claims := resolveOptions(s, cfg, paths, rv).Claims
	if claimwork.RestackBlocked(t) {
		if err := claims.BlockRestack(ctx, t, reason); err != nil {
			return err
		}
	} else if err := s.SetTaskStatus(ctx, t.ID, store.TaskBlocked, "", reason); err != nil {
		return fmt.Errorf("block %s (%s): %w", t.ID, reason, err)
	}
	if err := claims.RecordBudget(ctx, t, f.BudgetRef); err != nil {
		return err
	}
	return &BlockedError{Task: t.ID, Reason: reason, BudgetRef: f.BudgetRef}
}

// CheckWorktree refuses to move a branch whose worktree is not on it or has uncommitted
// changes.
func CheckWorktree(ctx context.Context, br store.Branch) error {
	if !gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
		return fmt.Errorf("worktree %s is not a checkout of %s; restore it before rebasing", br.Worktree, br.Name)
	}
	dirty, err := gitx.HasChanges(ctx, br.Worktree)
	if err != nil {
		return err
	}
	if dirty {
		return fmt.Errorf("worktree %s has uncommitted changes; commit or discard them, then rebase again", br.Worktree)
	}
	return nil
}
