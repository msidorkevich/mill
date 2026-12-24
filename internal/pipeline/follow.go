package pipeline

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// FollowedEvent records a task moved onto its dependency's new head by Follow, with the old
// and the new parent heads.
const FollowedEvent = "task-followed"

// FollowMoved is what a FollowMove did to the task's branch.
type FollowMoved struct {
	OntoSHA  string // the dependency head the task was moved onto: the new parent head
	OldStart string // the starting point before the move: the old parent head
	NewStart string
	OldHead  string
	NewHead  string
	UpToDate bool // the branch already held the dependency's head: nothing changed
	Resolved bool // the resolver agent resolved a conflict of the move
	// Failed is the reason the move failed in a way the task's own change must fix (the
	// resolver could not resolve a conflict). The branch is unchanged.
	Failed string
}

// FollowMove moves task t's own commits (from its starting point) onto its dependency's current
// head, running the resolver only on a conflict. Callers pass taskmove.Move with a resolver,
// which this package cannot import.
type FollowMove func(ctx context.Context, t store.Task) (FollowMoved, error)

// followKey carries a followRun in the context of a run that Follow starts.
type followKey struct{}

// followRun tells run that it follows a dependency's new head: with no findings it starts with
// a gate-only attempt at the moved head; with findings (a failed move) it starts a normal
// implement attempt with them.
type followRun struct {
	findings []prompt.Finding
}

func followFrom(ctx context.Context) (followRun, bool) {
	fr, ok := ctx.Value(followKey{}).(followRun)
	return fr, ok
}

// Follow moves a task whose own change was verified onto its dependency's current head with
// move, then runs the gate and the verifier at the new head. The implementer runs only when the
// move, the gate or the verifier fails, as a normal attempt with those findings. A task whose
// own diff (the patch id of StartSHA..head) is unchanged keeps its approval; otherwise the
// approval is cleared. A move records a task-followed event with the old and new parent heads.
// The caller holds the task's claim.
func (p *Pipeline) Follow(ctx context.Context, taskID string, move FollowMove) (Outcome, error) {
	if p.Config != nil {
		return p.snapshot(p.Config()).Follow(ctx, taskID, move)
	}
	t, err := p.Store.GetTask(ctx, taskID)
	if err != nil {
		return Outcome{}, err
	}
	br, err := p.Store.GetBranch(ctx, taskID)
	if errors.Is(err, store.ErrNotFound) {
		return Outcome{}, fmt.Errorf("task %s has no branch yet, so there is nothing to follow; run it first", taskID)
	}
	if err != nil {
		return Outcome{}, err
	}
	oldPatch, err := p.followPatchID(ctx, branchStart(br), br.HeadSHA)
	if err != nil {
		return Outcome{}, fmt.Errorf("read the own change of %s before following its dependency: %w", taskID, err)
	}
	mv, err := move(ctx, t)
	if err != nil {
		return Outcome{}, fmt.Errorf("move %s onto its dependency's new head: %w", taskID, err)
	}
	if mv.UpToDate {
		p.logf("%s: already on its dependency's head %s; nothing to follow", taskID, strx.ShortN(mv.OntoSHA, 10))
		return Outcome{Status: t.Status, HeadSHA: br.HeadSHA}, nil
	}
	fr := followRun{}
	if mv.Failed != "" {
		fr.findings = []prompt.Finding{{Source: "mill", Issue: "moving the branch onto the new head of its dependency failed: " + mv.Failed}}
		p.logf("%s: moving onto the new head of its dependency failed; the implementer fixes it: %s", taskID, mv.Failed)
	} else {
		goalID, _ := store.SplitTaskID(taskID)
		if _, err := p.Store.AppendEvent(ctx, FollowedEvent, goalID, taskID, map[string]any{
			"old_parent_head": mv.OldStart, "new_parent_head": mv.OntoSHA,
			"old_head": mv.OldHead, "new_head": mv.NewHead, "resolved": mv.Resolved,
		}); err != nil {
			return Outcome{}, err
		}
		p.logf("%s: followed its dependency from %s to %s", taskID, strx.ShortN(mv.OldStart, 10), strx.ShortN(mv.OntoSHA, 10))
		if t.Approved {
			newPatch, err := p.followPatchID(ctx, mv.NewStart, mv.NewHead)
			if err != nil {
				return Outcome{}, fmt.Errorf("read the own change of %s after following its dependency: %w", taskID, err)
			}
			if newPatch != oldPatch {
				if err := p.Store.ClearApproval(ctx, taskID, "its own change changed when it moved onto the new head of its dependency"); err != nil {
					return Outcome{}, err
				}
			}
		}
	}

	out, err := p.Run(context.WithValue(ctx, followKey{}, fr), taskID)
	if err != nil {
		return out, err
	}
	return out, p.followApproval(context.WithoutCancel(ctx), taskID, oldPatch)
}

// followApproval keeps the approval of a task that is still approved after Follow when its own
// diff is unchanged (moving it to the latest attempt once verified), and clears it otherwise.
func (p *Pipeline) followApproval(ctx context.Context, taskID, oldPatch string) error {
	t, err := p.Store.GetTask(ctx, taskID)
	if err != nil {
		return err
	}
	if !t.Approved {
		return nil
	}
	br, err := p.Store.GetBranch(ctx, taskID)
	if err != nil {
		return err
	}
	patch, err := p.followPatchID(ctx, branchStart(br), br.HeadSHA)
	if err != nil {
		return fmt.Errorf("read the own change of %s after following its dependency: %w", taskID, err)
	}
	if patch != oldPatch {
		return p.Store.ClearApproval(ctx, taskID, "its own change changed while it followed the new head of its dependency")
	}
	if t.Status != store.TaskVerified {
		return nil
	}
	n, err := p.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		return err
	}
	return p.Store.KeepApproval(ctx, taskID, n, "its own change is unchanged after following the new head of its dependency")
}

// branchStart is the commit a branch's own commits start from.
func branchStart(br store.Branch) string {
	if br.StartSHA != "" {
		return br.StartSHA
	}
	return br.BaseSHA
}

// followPatchID returns the stable patch id of the diff start..head: equal ids mean the same
// own change. An empty diff has the empty id.
func (p *Pipeline) followPatchID(ctx context.Context, start, head string) (string, error) {
	diff, err := gitx.Run(ctx, p.Paths.Root, "diff", "--no-color", "--no-ext-diff", "--binary", start, head, "--")
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(diff) == "" {
		return "", nil
	}
	ids, err := gitx.RunInput(ctx, p.Paths.Root, diff+"\n", "patch-id", "--stable")
	if err != nil {
		return "", err
	}
	f := strings.Fields(ids)
	if len(f) == 0 {
		return "", fmt.Errorf("git patch-id printed no id for %s..%s", strx.ShortN(start, 10), strx.ShortN(head, 10))
	}
	return f[0], nil
}
