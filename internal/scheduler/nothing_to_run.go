package scheduler

import (
	"context"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/store"
)

// stopReasonRunes caps the length of a task's reason in StoppedBy.Line.
const stopReasonRunes = 80

// StoppedBy is the blocked or failed task because of which a run of its goal starts nothing.
type StoppedBy struct {
	TaskID string
	Status string // blocked or failed
	Reason string // the first line of the task's reason, cut short; "" when it has none
	HeldBy string // the rejected task to reopen; "" when `mill task retry` retries the task
}

// Line says that there is nothing to run and why. It ends with retry, how to retry the task,
// or with the `mill review reopen` a rejected or held task needs instead.
func (b StoppedBy) Line(retry string) string {
	line := fmt.Sprintf("nothing to run: %s is %s", b.TaskID, b.Status)
	if b.Reason != "" {
		line += " (" + b.Reason + ")"
	}
	if b.HeldBy != "" {
		retry = fmt.Sprintf("reopen it with `mill review reopen %s`", b.HeldBy)
	}
	return line + "; " + retry
}

// GoalReader is what CheckGoal reads from the store. *store.Store satisfies it.
type GoalReader interface {
	GetGoal(ctx context.Context, id string) (store.Goal, error)
	GoalTasks(ctx context.Context, goalID string) ([]store.Task, error)
}

// NothingToRunReader is what NothingToRun reads from the store.
type NothingToRunReader interface {
	GoalReader
	GetTask(ctx context.Context, id string) (store.Task, error)
	TaskDeps(ctx context.Context, taskID string) ([]string, error)
	RetryRequests(ctx context.Context) ([]store.RetryRequest, error)
}

// NothingToRun returns the task that stops goalID when a run of it without --retry-blocked
// would start nothing: the first blocked or failed task in plan order, one that can be retried
// before a rejected or held one. It returns nil when the run may have something to do, and for
// a draft or finished goal, about which the run itself says why. It changes nothing.
func NothingToRun(ctx context.Context, s NothingToRunReader, goalID string) (*StoppedBy, error) {
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		return nil, err
	}
	switch g.Status {
	case store.GoalApproved, store.GoalRunning, store.GoalBlocked, store.GoalDone:
	default:
		return nil, nil
	}
	tasks, err := s.GoalTasks(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("list the tasks of goal %s: %w", goalID, err)
	}
	status := map[string]string{}
	// The watch after the run keeps a goal with a published task or one queued to publish, and
	// its passes retry the restack of blocked tasks, also of one held for a flaky gate once the
	// base moved (its fix landed).
	watched := false
	for _, t := range tasks {
		status[t.ID] = t.Status
		if t.Status == store.TaskPublished || (t.Status == store.TaskVerified && t.Approved) {
			watched = true
		}
	}
	var retryable, held *store.Task
	for i, t := range tasks {
		switch t.Status {
		case store.TaskRunning:
			return nil, nil
		case store.TaskPending:
			ready, err := pendingReady(ctx, s, t.ID, status)
			if err != nil {
				return nil, err
			}
			if ready {
				return nil, nil
			}
		case store.TaskBlocked, store.TaskFailed:
			switch {
			case t.HeldBy != "":
				if held == nil {
					held = &tasks[i]
				}
			case watched && claimwork.RestackBlocked(t):
				return nil, nil
			case retryable == nil:
				retryable = &tasks[i]
			}
		}
	}
	t := retryable
	if t == nil {
		t = held
	}
	if t == nil {
		return nil, nil
	}
	reqs, err := s.RetryRequests(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range reqs {
		sameRepo := r.RepoRoot == "" || g.Root == "" || r.RepoRoot == g.Root
		if r.GoalID == goalID || (r.GoalID == "" && sameRepo) {
			return nil, nil
		}
	}
	return &StoppedBy{TaskID: t.ID, Status: t.Status, Reason: shortReason(t.Reason), HeldBy: t.HeldBy}, nil
}

// pendingReady reports whether every dependency of pending task id is done. status holds the
// statuses of the goal's tasks; a dependency outside it is read from the store and added.
func pendingReady(ctx context.Context, s NothingToRunReader, id string, status map[string]string) (bool, error) {
	deps, err := s.TaskDeps(ctx, id)
	if err != nil {
		return false, fmt.Errorf("task %s: read its dependencies: %w", id, err)
	}
	for _, d := range deps {
		ds, ok := status[d]
		if !ok {
			dt, err := s.GetTask(ctx, d)
			if err != nil {
				return false, fmt.Errorf("task %s: read its dependency: %w", id, err)
			}
			ds = dt.Status
			status[d] = ds
		}
		if !store.Done(ds) {
			return false, nil
		}
	}
	return true, nil
}

// shortReason returns the first line of reason, cut between characters to stopReasonRunes.
func shortReason(reason string) string {
	line := strings.TrimSpace(reason)
	if i := strings.IndexAny(line, "\r\n"); i >= 0 {
		line = strings.TrimSpace(line[:i])
	}
	if r := []rune(line); len(r) > stopReasonRunes {
		line = strings.TrimSpace(string(r[:stopReasonRunes-1])) + "…"
	}
	return line
}
