package pipeline

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// rebaseBeforeGate moves the own commits of task t's branch br onto the current tip of its
// base (the head of its unlanded dependency, or the base branch), so that the gate checks the
// change together with what is on the base now. A branch that holds the tip, and one whose
// dependency is being redone (the scheduler moves the task later), is left alone. A move is
// recorded in the branch row and as a task-rebased event. A conflict the resolver could not
// settle leaves the branch and the worktree at the old head and is returned as a finding for
// the implementer. A resolver that had to stop returns a *stoppedError.
func (p *Pipeline) rebaseBeforeGate(ctx context.Context, t store.Task, br store.Branch) (_ store.Branch, moved bool, conflict *prompt.Finding, err error) {
	tg, err := fanin.Start(ctx, p.Store, p.Cfg, p.Paths.Root, t)
	if err != nil {
		return br, false, nil, fmt.Errorf("work out the current base of %s before its gate: %w", t.ID, err)
	}
	if tg.Wait != "" {
		return br, false, nil, nil
	}
	if tg.Warning != "" {
		p.logf("%s: warning: %s", t.ID, tg.Warning)
	}
	move, err := tg.Moved(ctx, p.Paths.Root, br)
	if err != nil {
		return br, false, nil, fmt.Errorf("check whether %s holds the current tip of %s: %w", t.ID, tg.Onto, err)
	}
	if !move {
		// Moved does not compare the tip for a task based on the base branch itself.
		holds, err := gitx.IsAncestor(ctx, p.Paths.Root, tg.BaseSHA, br.HeadSHA)
		if err != nil {
			return br, false, nil, fmt.Errorf("check whether %s holds the current tip of %s: %w", t.ID, tg.Onto, err)
		}
		if holds {
			return br, false, nil, nil
		}
	}

	oldStart, oldHead := branchStart(br), br.HeadSHA
	br, err = p.moveOnto(ctx, t, br, tg)
	if err != nil {
		// A conflict joined with a failed restore is not the implementer's to fix, and neither
		// is a resolver that a cancel ended.
		var ce *fanin.ConflictError
		if errors.As(err, &ce) && errors.Unwrap(err) == error(ce) && ctx.Err() == nil {
			return br, false, &prompt.Finding{Source: "mill", Issue: fmt.Sprintf(
				"the task's change conflicts with what is on its base %s at %s now: %v; the branch was left where it was: make the task's change compatible with what is on %s",
				tg.Onto, strx.ShortN(tg.BaseSHA, 10), ce, tg.Onto)}, nil
		}
		return br, false, nil, err
	}

	// The branch has moved in git: record it even when ctx is cancelled now.
	ctx = context.WithoutCancel(ctx)
	if err := p.Store.SaveBranch(ctx, br); err != nil {
		return br, false, nil, fmt.Errorf("%s was moved to %s but recording it failed: %w; run `git reset --hard %s` in %s and retry the task", t.ID, strx.ShortN(br.HeadSHA, 10), err, oldHead, br.Worktree)
	}
	goalID, _ := store.SplitTaskID(t.ID)
	if _, err := p.Store.AppendEvent(ctx, "task-rebased", goalID, t.ID, store.TaskRebasedData{OldStart: oldStart, NewStart: br.StartSHA, Onto: tg.Onto}); err != nil {
		return br, true, nil, fmt.Errorf("record that %s was moved onto %s: %w", t.ID, tg.Onto, err)
	}
	p.logMoved(t, oldStart, tg)
	return br, true, nil, nil
}
