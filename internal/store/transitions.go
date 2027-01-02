package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// taskTransitions is the single table of allowed task-status changes, from status to the
// statuses it may become. Writing a task's current status again is always allowed and is not
// listed. Every status write in this package goes through setTaskStatusTx, which refuses a
// change not listed here.
var taskTransitions = map[string][]string{
	TaskPending: {
		TaskRunning, // a run starts
		TaskBlocked, // the scheduler blocks it before it runs; a rejected dependency holds it
		TaskDropped, // dropped before it ever ran
		TaskLanded,  // sync found its published commit merged (it was sent back or retried after publishing)
	},
	TaskRunning: {
		TaskPending,  // interrupted, recovered, paused for a limit or an expired login
		TaskVerified, // the pipeline verified it
		TaskFailed,   // the pipeline failed
		TaskBlocked,  // the pipeline blocked it; a rejected dependency holds it
		TaskLanded,   // sync found its published commit merged while none of its attempts runs
	},
	TaskVerified: {
		TaskRunning,   // a fixer runs on it again
		TaskPublished, // published for review
		TaskLanded,    // landing detected
		TaskBlocked,   // a restack conflicted; rejected; a rejected dependency holds it
		TaskPending,   // changes requested; retried
	},
	TaskPublished: {
		TaskRunning,  // the CI fixer runs on it
		TaskVerified, // a fixer verified its new code, before it is published again
		TaskLanded,   // landing detected
		TaskBlocked,  // a restack conflicted; rejected; a rejected dependency holds it
		TaskPending,  // changes requested; retried
		TaskCIGreen,  // CI passed on the published head
		TaskCIRed,    // CI failed on the published head
	},
	TaskCIGreen: {
		TaskRunning,   // a fixer runs on it
		TaskVerified,  // a fixer verified its new code, before it is published again
		TaskLanded,    // landing detected
		TaskBlocked,   // a restack conflicted; rejected; a rejected dependency holds it
		TaskPending,   // changes requested; retried
		TaskCIRed,     // a later CI result failed
		TaskPublished, // CI runs again, or a new head was published
		TaskMergeable, // the keeper marked its PR ready for review
	},
	TaskCIRed: {
		TaskRunning,   // the CI fixer runs on it
		TaskVerified,  // a fixer verified its new code, before it is published again
		TaskLanded,    // landing detected
		TaskBlocked,   // a restack conflicted; rejected; a rejected dependency holds it
		TaskPending,   // changes requested; retried
		TaskCIGreen,   // a later CI result passed
		TaskPublished, // CI runs again, or a new head was published
	},
	TaskMergeable: {
		TaskRunning,   // a fixer runs on it
		TaskVerified,  // a fixer verified its new code, before it is published again
		TaskLanded,    // landing detected
		TaskBlocked,   // a restack conflicted; rejected; a rejected dependency holds it
		TaskPending,   // changes requested; retried
		TaskCIRed,     // a later CI result failed
		TaskPublished, // CI runs again, or a new head was published
	},
	TaskBlocked: {
		TaskPending,   // retried
		TaskRunning,   // a fixer runs on it
		TaskVerified,  // a restack succeeded, restoring the status it had
		TaskPublished, // a restack succeeded, restoring the status it had
		TaskFailed,    // a run on it failed
		TaskDropped,   // dropped by the operator
		TaskLanded,    // sync found the published branch of a restack-blocked task merged
		TaskCIGreen,   // a restack succeeded, restoring the status it had
		TaskCIRed,     // a restack succeeded, restoring the status it had
		TaskMergeable, // a restack succeeded, restoring the status it had
	},
	TaskFailed: {
		TaskPending, // retried
		TaskRunning, // run again
		TaskBlocked, // a rejected dependency holds it
		TaskLanded,  // sync found the commit it was once published at merged
	},
	TaskLanded:  nil,
	TaskDropped: nil,
}

// LegalTaskTransition reports whether a task may change status from from to to. A write of
// the status a task already has is always legal.
func LegalTaskTransition(from, to string) bool {
	if from == to {
		return true
	}
	for _, s := range taskTransitions[from] {
		if s == to {
			return true
		}
	}
	return false
}

// NextTaskStatuses returns the statuses a task in status from may become, in table order.
// The result is a copy the caller may change.
func NextTaskStatuses(from string) []string {
	return append([]string(nil), taskTransitions[from]...)
}

// TaskStatusPath returns the shortest list of statuses to set, one after another, to take a
// task from status from to status to through allowed transitions. The list ends in to; it is empty when from equals to. Among paths of the same
// length, the one that comes first in table order wins.
func TaskStatusPath(from, to string) ([]string, error) {
	if _, ok := taskTransitions[from]; !ok {
		return nil, fmt.Errorf("unknown task status %q; use one of the statuses in the transition table", from)
	}
	if _, ok := taskTransitions[to]; !ok {
		return nil, fmt.Errorf("unknown task status %q; use one of the statuses in the transition table", to)
	}
	if from == to {
		return []string{}, nil
	}
	prev := map[string]string{from: ""}
	queue := []string{from}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, next := range NextTaskStatuses(cur) {
			if _, seen := prev[next]; seen {
				continue
			}
			prev[next] = cur
			if next == to {
				var path []string
				for s := to; s != from; s = prev[s] {
					path = append([]string{s}, path...)
				}
				return path, nil
			}
			queue = append(queue, next)
		}
	}
	return nil, fmt.Errorf("no chain of allowed transitions connects task status %s to %s", from, to)
}

// statusOpts are the options of setTaskStatusTx.
type statusOpts struct {
	// clearApprovalOnPending clears the task's approval, recording approvalReason, when the
	// new status is pending.
	clearApprovalOnPending bool
	approvalReason         string
	// startRun, when the task becomes running, sets its return_status: the status it had
	// when fixer is set and it was verified or published (see IsPublished; what a fixer run
	// goes back to when its process is killed, see RecoverInterrupted), otherwise empty.
	startRun bool
	fixer    bool
	// clearReturn, when the task leaves running, clears its return_status: the fixer run
	// ended. A held task is blocked, never running, so its return_status is not touched.
	clearReturn bool
	// restackFrom, set only by BlockRestack, is the exact status (verified or published, see
	// IsPublished) a task blocked by a restack had; it is written to restack_from with the block.
	restackFrom string
	// sentBack, set only by RequestChanges, marks the task sent back (sent_back = 1); every
	// other status change clears the mark.
	sentBack bool
	// publishBlocked, set only by BlockPublish, is the approved attempt of a task whose
	// publish failed; every other status change clears the mark.
	publishBlocked int
	// publishBlockCause, set only by BlockPublishCause, is written to publish_block_cause with
	// publishBlocked; every other status change clears it.
	publishBlockCause string
}

// setTaskStatusTx changes task id's status, phase and reason inside tx, after checking that
// the change is an allowed transition. It returns the status the task had and the task's goal
// id ("" for a standalone task), so the caller can name the goal in the event it records. A
// refused change leaves the row unchanged; the caller records its own event only after this
// succeeds. A store scoped to a repository refuses a task of another repository with
// *OtherRepoError.
func (s *Store) setTaskStatusTx(ctx context.Context, tx *sql.Tx, id, to, phase, reason string, opts statusOpts) (from, goalID string, err error) {
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, COALESCE(goal_id, ''), repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&from, &goalID, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return "", "", fmt.Errorf("task %s: read its status: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return from, goalID, err
	}
	if !LegalTaskTransition(from, to) {
		return from, goalID, fmt.Errorf("task %s: cannot change status from %s to %s: not an allowed transition; nothing was changed", id, from, to)
	}
	// The block state moves with the status: a block records its phase (and restack_from
	// only when BlockRestack blocks); verified, published, landed and dropped clear both; any
	// other status (a reset to pending, a run) keeps blocked_phase and clears restack_from.
	// sent_back is set only when RequestChanges sends the task back and cleared otherwise,
	// and publish_blocked and publish_block_cause likewise only when BlockPublish blocks. Every status write clears wait_reason and wait,
	// and every write that leaves blocked clears the block's clear condition (see SetBlockClear).
	q := `UPDATE tasks SET status = ?, phase = ?, reason = ?, updated_at = ?, restack_from = ?, sent_back = ?, publish_blocked = ?, publish_block_cause = ?, wait_reason = '', wait = '' WHERE id = ?`
	args := []any{to, phase, reason, s.ts(), opts.restackFrom, opts.sentBack, opts.publishBlocked, opts.publishBlockCause, id}
	switch {
	case to == TaskBlocked:
		q = `UPDATE tasks SET status = ?, phase = ?, reason = ?, updated_at = ?, restack_from = ?, blocked_phase = ?, sent_back = ?, publish_blocked = ?, publish_block_cause = ?, wait_reason = '', wait = '' WHERE id = ?`
		args = []any{to, phase, reason, s.ts(), opts.restackFrom, phase, opts.sentBack, opts.publishBlocked, opts.publishBlockCause, id}
	case Done(to) || to == TaskDropped:
		q = `UPDATE tasks SET status = ?, phase = ?, reason = ?, updated_at = ?, restack_from = '', blocked_phase = '', sent_back = ?, publish_blocked = ?, publish_block_cause = ?, wait_reason = '', wait = '' WHERE id = ?`
		args = []any{to, phase, reason, s.ts(), opts.sentBack, opts.publishBlocked, opts.publishBlockCause, id}
	}
	if _, err := tx.ExecContext(ctx, q, args...); err != nil {
		return from, goalID, fmt.Errorf("task %s: set status %s: %w", id, to, err)
	}
	if to != TaskBlocked {
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET clear_kind = '', clear_ref = '', clear_free = 0 WHERE id = ?`, id); err != nil {
			return from, goalID, fmt.Errorf("task %s: clear what cleared its block: %w", id, err)
		}
	}
	switch {
	case opts.startRun && to == TaskRunning && from != TaskRunning:
		ret := ""
		if opts.fixer && (from == TaskVerified || IsPublished(from)) {
			ret = from
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET return_status = ? WHERE id = ?`, ret, id); err != nil {
			return from, goalID, fmt.Errorf("task %s: record the status its run returns to: %w", id, err)
		}
	case opts.clearReturn && from == TaskRunning && to != TaskRunning:
		// A fixer run that did not get the task verified gives up the approval it kept while
		// it ran (see StartAttempt); a verified one leaves it to the keeper.
		if to != TaskVerified {
			if err := s.clearApprovalTx(ctx, tx, goalID, id, "the fixer ended "+to+": "+reason); err != nil {
				return from, goalID, err
			}
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET return_status = '' WHERE id = ?`, id); err != nil {
			return from, goalID, fmt.Errorf("task %s: clear the status its fixer returns to: %w", id, err)
		}
	}
	if opts.clearApprovalOnPending && to == TaskPending {
		if err := s.clearApprovalTx(ctx, tx, goalID, id, opts.approvalReason); err != nil {
			return from, goalID, err
		}
	}
	// A task leaving blocked may unblock its goal. A drop recomputes the goal itself (see
	// updateGoalAfterDropTx), since an all-dropped goal becomes dropped instead.
	if from == TaskBlocked && to != TaskBlocked && to != TaskDropped {
		if err := s.unblockGoalTx(ctx, tx, goalID); err != nil {
			return from, goalID, fmt.Errorf("task %s: %w", id, err)
		}
	}
	return from, goalID, nil
}
