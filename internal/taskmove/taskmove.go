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
// With rv set, a conflict of a linear move is resolved instead (MoveResolving): a move that
// fails blocks the task and returns a *BlockedError, and one that finds no agent slot returns
// ErrNoAgentSlot. A fan-in restack never resolves.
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
		return Restack(ctx, s, cfg, paths, t, br, mr)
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
	o := restack.Options{
		Pipeline: rv.Pipeline, Store: s, Cfg: cfg, Origin: store.OriginResolve, Verify: true,
		Claims: &claimwork.Worker{Store: s, Out: rv.Out, Cfg: cfg, Paths: paths, Host: rv.Pipeline.Host,
			MaxParallelGates: cfg.MaxParallelGates, Who: rv.Who, Verb: "rebased"},
		Gate: func(ctx context.Context, t store.Task, br store.Branch) (gate.Result, error) {
			po := publish.Options{Store: s, Cfg: cfg, Paths: paths, Host: rv.Pipeline.Host, TaskID: t.ID, Out: rv.Out,
				MaxParallelGates: cfg.MaxParallelGates}
			return publish.GateAtHead(ctx, po, t, br, "rebase")
		},
	}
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
		return mr, &BlockedError{Task: id, Reason: res.Reason, SentBack: res.SentBack}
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
// that have not landed and replays the task's own commits. A conflict aborts and leaves the
// branch unchanged. It is the fan-in step of Move, which fills mr; call Move instead.
func Restack(ctx context.Context, s *store.Store, cfg config.Config, paths project.Paths, t store.Task, br store.Branch, mr Result) (_ Result, err error) {
	id := t.ID
	root := paths.Root
	tg, err := fanin.Plan(ctx, s, cfg, root, t)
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
		tip, err := gitx.RevParse(ctx, root, p.Branch)
		if err != nil {
			return mr, fmt.Errorf("dependency branch %q: %w", p.Branch, err)
		}
		tg.Parents[i].Head = tip
		if i == 0 {
			tg.BaseSHA = tip
		}
	}
	mr.Onto, mr.OntoSHA = tg.Onto, tg.BaseSHA

	if err := CheckWorktree(ctx, br); err != nil {
		return mr, err
	}
	head, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return mr, err
	}
	if head != br.HeadSHA {
		return mr, fmt.Errorf("branch %s is at %s but mill recorded head %s; reset it to the recorded head before rebasing", br.Name, strx.ShortN(head, 10), strx.ShortN(br.HeadSHA, 10))
	}
	mr.OldHead = head
	moved, err := tg.Moved(ctx, root, br)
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
	if err := s.SetMovePhase(ctx, id, store.MovePhaseRebasing(tg.Onto), ""); err != nil {
		return mr, fmt.Errorf("%s: record the move phase on its claim: %w", id, err)
	}
	fr, err := fanin.Restack(ctx, fanin.Options{Branch: br, Target: tg})
	var ce *fanin.ConflictError
	if errors.As(err, &ce) {
		mr.ConflictFiles, mr.ConflictStep = ce.Files, ce.Step
		return mr, &ConflictError{Task: id, Onto: tg.Onto, Files: ce.Files, Step: ce.Step}
	}
	if err != nil {
		return mr, err
	}

	br.Base, br.BaseSHA, br.StartSHA, br.HeadSHA = tg.Base, tg.BaseSHA, fr.StartSHA, fr.Head
	if err := s.SaveBranch(ctx, br); err != nil {
		return mr, fmt.Errorf("the branch was restacked to %s but recording it failed: %w; run `git reset --hard %s` in %s, or record the new head", strx.ShortN(fr.Head, 10), err, head, br.Worktree)
	}
	mr.NewStart, mr.NewHead, mr.Merged = fr.StartSHA, fr.Head, fr.Merged
	goalID, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-rebased", goalID, id, map[string]any{"old_start": mr.OldStart, "new_start": fr.StartSHA, "onto": tg.Onto, "merged": fr.Merged}); err != nil {
		return mr, err
	}
	return mr, nil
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
