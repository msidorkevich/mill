// Package waits derives what every waiting task waits on from the store alone. It only reads the
// store, and no decision of it depends on the text of a wait or of a block.
package waits

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/blockclear"
	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// markedReadyEvent is the kind of the keeper's event for a PR marked ready (its
// MarkedReadyEvent).
const markedReadyEvent = "marked-ready"

// Options configure All and Of. What a task waits on needs none of them: they are for telling
// whether the wait is dead.
type Options struct {
	// Now is the clock. Without it a wait for a CI run is never dead.
	Now func() time.Time
	// CIStartGrace is how long the CI of a published commit may take to report anything.
	CIStartGrace time.Duration
	// SameTree reports whether commits a and b have the same tree. Without it a combined wait
	// that needs it is not dead.
	SameTree func(ctx context.Context, a, b string) (bool, error)
}

// TaskWait is what one task waits on.
type TaskWait struct {
	TaskID string     `json:"task_id"`
	Status string     `json:"status"`
	Wait   store.Wait `json:"wait"`
	// Dead is whether nothing will end the wait, as what it names is gone; Why says what is.
	Dead bool   `json:"dead"`
	Why  string `json:"why,omitempty"`
}

// Text is the sentence mill shows for w.
func (w TaskWait) Text() string {
	if w.Dead {
		return fmt.Sprintf("waits for %s, but %s", awaited(w.Wait), w.Why)
	}
	return w.Wait.Text()
}

// All returns what each waiting task of the store's repository waits on, one TaskWait per task,
// sorted by task id. A task that waits on nothing is left out.
func All(ctx context.Context, s *store.Store, o Options) ([]TaskWait, error) {
	sums, err := s.TaskSummaries(ctx, "")
	if err != nil {
		return nil, fmt.Errorf("list the tasks for what they wait on: %w", err)
	}
	var ids []string
	for _, t := range sums {
		if !store.Finished(t.Status) {
			ids = append(ids, t.ID)
		}
	}
	return derive(ctx, s, ids, o)
}

// Of returns what task id waits on, the same as All does for it; ok is false when it waits on
// nothing.
func Of(ctx context.Context, s *store.Store, id string, o Options) (w TaskWait, ok bool, err error) {
	ws, err := derive(ctx, s, []string{id}, o)
	if err != nil || len(ws) == 0 {
		return TaskWait{}, false, err
	}
	return ws[0], true, nil
}

// derive returns the waits of those of the tasks ids that wait, sorted by task id.
func derive(ctx context.Context, s *store.Store, ids []string, o Options) ([]TaskWait, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	approvals, err := s.ApprovalWaits(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("read what the approved tasks wait on: %w", err)
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return nil, fmt.Errorf("read which claimed tasks wait for a gate slot: %w", err)
	}
	d := deriver{s: s, opts: o, approvals: approvals, claims: claims}
	var out []TaskWait
	for _, id := range ids {
		t, err := s.GetTask(ctx, id)
		if err != nil {
			return nil, fmt.Errorf("read task %s for what it waits on: %w", id, err)
		}
		w, err := d.wait(ctx, t)
		if err != nil {
			return nil, err
		}
		if w.IsZero() {
			continue
		}
		why, err := d.dead(ctx, t, w)
		if err != nil {
			return nil, fmt.Errorf("tell whether what %s waits on can still happen: %w", id, err)
		}
		out = append(out, TaskWait{TaskID: id, Status: t.Status, Wait: w, Dead: why != "", Why: why})
	}
	slices.SortFunc(out, func(a, b TaskWait) int { return strings.Compare(a.TaskID, b.TaskID) })
	return out, nil
}

// deriver holds what derive reads once for all tasks.
type deriver struct {
	s         *store.Store
	opts      Options
	approvals map[string]store.Wait
	claims    map[string]store.TaskClaim
}

// wait is what t waits on, the zero wait when nothing: the first of its sources that applies.
func (d deriver) wait(ctx context.Context, t store.Task) (store.Wait, error) {
	published := store.IsPublished(t.Status)
	if (t.Status == store.TaskPending || published) && t.Wait != nil {
		return *t.Wait, nil
	}
	if store.Finished(t.Status) {
		return store.Wait{}, nil
	}
	if t.Status == store.TaskBlocked {
		return d.blockWait(ctx, t)
	}
	if t.Status == store.TaskVerified && t.Approved {
		if w, ok := d.approvals[t.ID]; ok {
			return w, nil
		}
	}
	if t.RestackWait != "" {
		return d.restackWait(ctx, t.ID)
	}
	if c, ok := d.claims[t.ID]; ok && c.MovePhase == store.MovePhaseWaitingForSlot {
		return store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotGates}, nil
	}
	if !published {
		return store.Wait{}, nil
	}
	unlanded, err := d.unlanded(ctx, t.ID)
	if err != nil {
		return store.Wait{}, err
	}
	if len(unlanded) > 0 {
		return store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: unlanded}, nil
	}
	return d.publishedWait(ctx, t)
}

// blockWait is what blocked task t waits on: its budget, what clears its block, or the operator.
func (d deriver) blockWait(ctx context.Context, t store.Task) (store.Wait, error) {
	br, err := d.branch(ctx, t.ID)
	if err != nil {
		return store.Wait{}, err
	}
	c := blockclear.Of(t, br)
	switch {
	case c.Kind == store.ClearBudget:
		return store.Wait{Kind: store.WaitBudget, Ref: c.Ref}, nil
	case blockclear.SelfClearing(c):
		return store.Wait{Kind: store.WaitBlock, For: c.Kind, Ref: c.Ref}, nil
	}
	return store.Wait{Kind: store.WaitOperator, Detail: t.Reason}, nil
}

// restackWait is the wait of task id, which waits to restack, on its first dependency that has
// not landed: a landed one has nothing left to move. Once all of them landed the next pass
// restacks the task, as every pass retries it.
func (d deriver) restackWait(ctx context.Context, id string) (store.Wait, error) {
	unlanded, err := d.unlanded(ctx, id)
	if err != nil {
		return store.Wait{}, err
	}
	if len(unlanded) == 0 {
		return store.Wait{Kind: store.WaitPass}, nil
	}
	return store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Tasks: unlanded[:1]}, nil
}

// unlanded lists the dependencies of task id that have not landed.
func (d deriver) unlanded(ctx context.Context, id string) ([]string, error) {
	deps, err := d.s.TaskDeps(ctx, id)
	if err != nil {
		return nil, fmt.Errorf("read the dependencies of %s for what it waits on: %w", id, err)
	}
	var out []string
	for _, dep := range deps {
		t, err := d.s.GetTask(ctx, dep)
		if err != nil {
			return nil, fmt.Errorf("read %s, a dependency of %s, for whether it landed: %w", dep, id, err)
		}
		if t.Status != store.TaskLanded {
			out = append(out, dep)
		}
	}
	return out, nil
}

// publishedWait is what published task t, whose dependencies all landed, waits on: the CI of its
// published commit, or the merge of its PR once that is marked ready. A task without a recorded
// published commit has neither.
func (d deriver) publishedWait(ctx context.Context, t store.Task) (store.Wait, error) {
	br, err := d.branch(ctx, t.ID)
	if err != nil || br.PublishedSHA == "" {
		return store.Wait{}, err
	}
	rec, found, err := cistatus.Latest(ctx, d.s, t.ID)
	if err != nil {
		return store.Wait{}, err
	}
	if !found || rec.SHA != br.PublishedSHA || rec.State != "success" && rec.State != "failure" {
		return store.Wait{Kind: store.WaitCIRun, Head: br.PublishedSHA}, nil
	}
	if t.Status != store.TaskCIGreen && t.Status != store.TaskMergeable {
		return store.Wait{}, nil
	}
	ready, err := d.markedReady(ctx, t.ID, br.PublishedSHA)
	if err != nil || !ready {
		return store.Wait{}, err
	}
	return store.Wait{Kind: store.WaitPRMerge, Tasks: []string{t.ID}}, nil
}

// markedReady reports whether the PR of task id was marked ready at commit sha.
func (d deriver) markedReady(ctx context.Context, id, sha string) (bool, error) {
	evs, err := d.s.TaskEvents(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the events of %s for whether it was marked ready: %w", id, err)
	}
	for _, e := range evs {
		if e.Kind != markedReadyEvent {
			continue
		}
		var data store.MarkedReadyData
		if err := json.Unmarshal(e.Data, &data); err != nil {
			return false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", e.Kind, e.Seq, id, err)
		}
		if data.Head == sha {
			return true, nil
		}
	}
	return false, nil
}

// branch is the branch of task id, the zero one when it has none.
func (d deriver) branch(ctx context.Context, id string) (store.Branch, error) {
	br, err := d.s.GetBranch(ctx, id)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return store.Branch{}, fmt.Errorf("read the branch of %s for what it waits on: %w", id, err)
	}
	return br, nil
}
