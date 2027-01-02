package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/budget"
)

// ReviewTask is a task awaiting review (verified) or a merge (published, see IsPublished).
type ReviewTask struct {
	TaskSummary
	PublishedRef    string `json:"published_ref,omitempty"`
	Approved        bool   `json:"approved,omitempty"`
	ApprovedAt      string `json:"approved_at,omitempty"`
	ApprovedAttempt int    `json:"approved_attempt,omitempty"`
}

// ReviewTasks lists verified and published (see IsPublished) tasks, oldest first (created_at, then id).
func (s *Store) ReviewTasks(ctx context.Context) ([]ReviewTask, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.title, t.status, t.phase,
		COALESCE(MAX(a.n), 0), COALESCE(SUM(a.input_tokens), 0), COALESCE(SUM(a.output_tokens), 0),
		COALESCE(SUM(a.cache_write_tokens), 0), COALESCE(SUM(a.cache_read_tokens), 0), COALESCE(SUM(a.cost_usd), 0),
		COALESCE((SELECT b.published_ref FROM branches b WHERE b.task_id = t.id), ''),
		t.approved_at, t.approved_attempt
		FROM tasks t LEFT JOIN attempts a ON a.task_id = t.id
		WHERE t.status IN (?, ?, ?, ?, ?) AND `+s.repoCond("t.repo_root")+`
		GROUP BY t.id ORDER BY t.created_at, t.id`, s.withRepo(TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ReviewTask
	for rows.Next() {
		var t ReviewTask
		var u budget.Usage
		var approvedAt sql.NullString
		var approvedAttempt sql.NullInt64
		if err := rows.Scan(&t.ID, &t.Title, &t.Status, &t.Phase, &t.Attempts,
			&u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens, &u.CostUSD, &t.PublishedRef,
			&approvedAt, &approvedAttempt); err != nil {
			return nil, err
		}
		t.Approved = approvedAt.Valid
		t.ApprovedAt = approvedAt.String
		t.ApprovedAttempt = int(approvedAttempt.Int64)
		t.Usage = u
		out = append(out, t)
	}
	return out, rows.Err()
}

// TaskDescendants returns every task that depends on taskID, directly or transitively, in
// breadth-first order without duplicates.
func (s *Store) TaskDescendants(ctx context.Context, taskID string) ([]string, error) {
	return taskGraphWalk(ctx, s.db, taskID, `SELECT task_id FROM deps WHERE depends_on = ? ORDER BY rowid`)
}

// taskGraphWalk walks the dependency graph from taskID breadth-first with next, a query that
// returns the neighbours of one task, and returns every task reached (taskID excluded)
// without duplicates.
func taskGraphWalk(ctx context.Context, q queryer, taskID, next string) ([]string, error) {
	seen := map[string]bool{taskID: true}
	var out []string
	queue := []string{taskID}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		rows, err := q.QueryContext(ctx, next, cur)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			if !seen[id] {
				seen[id] = true
				out = append(out, id)
				queue = append(queue, id)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	return out, nil
}

// RejectResult is what RejectTask did to the descendants of the rejected task: Held lists the
// tasks it put on hold, Skipped those it left alone because another live process runs them.
type RejectResult struct {
	Held    []string `json:"held,omitempty"`
	Skipped []string `json:"skipped,omitempty"`
}

// onHoldReason is the display reason of a task held because dependency id was rejected.
func onHoldReason(id string) string {
	return fmt.Sprintf("on hold: dependency %s was rejected", id)
}

// RejectTask rejects a task: it is blocked with reason (display only) and held by itself
// (held_by = id). Every descendant that is not landed or dropped is put on hold: blocked,
// held by id, with the status it goes back to on release (return_status: its status when
// verified or published, see IsPublished, else empty) and the display reason "on hold: dependency <id> was
// rejected". A descendant already held by another rejected task keeps its return status; a
// descendant that was itself rejected stays held by its own rejection. The approvals of the
// rejected task and of the held descendants are cleared, except that a descendant whose return
// status is a published one keeps its approval: its release restores it as it was. A descendant running
// under a live claim of a process other than c is skipped and left unchanged. The descendants
// are read and changed in one transaction, with a task-status event for each change.
func (s *Store) RejectTask(ctx context.Context, c Claimer, id, reason string) (RejectResult, error) {
	// Judge the claims before the transaction, so the liveness check (ps) never runs while
	// the write lock is held.
	_, dead, err := s.liveClaimSplit(ctx)
	if err != nil {
		return RejectResult{}, fmt.Errorf("reject %s: %w", id, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return RejectResult{}, fmt.Errorf("reject %s: %w", id, err)
	}
	defer tx.Rollback()
	desc, err := taskGraphWalk(ctx, tx, id, `SELECT task_id FROM deps WHERE depends_on = ? ORDER BY rowid`)
	if err != nil {
		return RejectResult{}, fmt.Errorf("reject %s: %w", id, err)
	}
	claims, err := s.allClaims(ctx, tx)
	if err != nil {
		return RejectResult{}, fmt.Errorf("reject %s: list task claims: %w", id, err)
	}
	gone := map[string]bool{}
	for _, d := range dead {
		gone[d.TaskID+"\x00"+d.Owner] = true
	}
	claimed := map[string]bool{}
	for _, cl := range claims {
		// A claim taken since the liveness read (always by a new owner) counts as live.
		if cl.Owner != c.Owner && !gone[cl.TaskID+"\x00"+cl.Owner] {
			claimed[cl.TaskID] = true
		}
	}
	set := func(tid, why, heldBy, returnStatus string) error {
		_, g, err := s.setTaskStatusTx(ctx, tx, tid, TaskBlocked, "", why, statusOpts{})
		if err != nil {
			return err
		}
		if err := setHoldTx(ctx, tx, tid, heldBy, returnStatus); err != nil {
			return err
		}
		if err := s.appendEventTx(ctx, tx, "task-status", g, tid,
			map[string]string{"status": TaskBlocked, "phase": "", "reason": why}); err != nil {
			return err
		}
		if IsPublished(returnStatus) {
			return nil
		}
		return s.clearApprovalTx(ctx, tx, g, tid, why)
	}
	if err := set(id, reason, id, ""); err != nil {
		return RejectResult{}, fmt.Errorf("reject %s: %w", id, err)
	}
	var res RejectResult
	for _, d := range desc {
		var status, heldBy, returnStatus string
		if err := tx.QueryRowContext(ctx, `SELECT status, held_by, return_status FROM tasks WHERE id = ?`, d).
			Scan(&status, &heldBy, &returnStatus); err != nil {
			return RejectResult{}, fmt.Errorf("reject %s: task %s: %w", id, d, err)
		}
		switch {
		case Finished(status), heldBy == d:
			continue
		case status == TaskRunning && claimed[d]:
			res.Skipped = append(res.Skipped, d)
			continue
		}
		if heldBy == "" {
			returnStatus = ""
			if status == TaskVerified || IsPublished(status) {
				returnStatus = status
			}
		}
		if err := set(d, onHoldReason(id), id, returnStatus); err != nil {
			return RejectResult{}, fmt.Errorf("reject %s: hold %s: %w", id, d, err)
		}
		res.Held = append(res.Held, d)
	}
	if err := tx.Commit(); err != nil {
		return RejectResult{}, fmt.Errorf("reject %s: %w", id, err)
	}
	return res, nil
}

// RequestChanges is the operator send-back (`mill review changes`): it records the findings
// (an attempt-findings event with the given attempt number) and sets the task pending with
// reason, marked sent back, in one transaction. The task-status event carries sent_back: true,
// so the send-back is still found after later status changes clear the task's flag. A rejected
// task is refused with ErrTaskRejected and a task held by a rejected dependency with
// ErrTaskHeld; nothing changes then.
func (s *Store) RequestChanges(ctx context.Context, id string, attempt int, findings any, reason string) error {
	return s.requestChanges(ctx, id, attempt, findings, reason, true, nil)
}

// RequestChangesWithEvent is RequestChanges with one more event of the given kind with data for
// the task, in the same transaction, so neither the send-back nor the event exists without the
// other.
func (s *Store) RequestChangesWithEvent(ctx context.Context, id string, attempt int, findings any, reason, kind string, data any) error {
	return s.requestChanges(ctx, id, attempt, findings, reason, true, &extraEvent{kind, data})
}

// CheckRequestChanges is RequestChanges for mill's own checks (the merge check): the task goes
// back to pending with the findings of attempt recorded and its approval cleared, but it is not
// marked sent back, since no operator sent it back.
func (s *Store) CheckRequestChanges(ctx context.Context, id string, attempt int, findings any, reason string) error {
	return s.requestChanges(ctx, id, attempt, findings, reason, false, nil)
}

// extraEvent is an event that requestChanges appends after those of the send-back.
type extraEvent struct {
	kind string
	data any
}

func (s *Store) requestChanges(ctx context.Context, id string, attempt int, findings any, reason string, sentBack bool, extra *extraEvent) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("request changes on %s: %w", id, err)
	}
	defer tx.Rollback()
	var g, heldBy string
	if err := tx.QueryRowContext(ctx, `SELECT COALESCE(goal_id, ''), held_by FROM tasks WHERE id = ?`, id).Scan(&g, &heldBy); err != nil {
		return fmt.Errorf("task %s: %w", id, err)
	}
	// A rejected task holds its dependents and a held task waits on its rejected dependency:
	// only ReopenRejected releases them, so a send-back here would strand the holds.
	switch {
	case heldBy == id:
		return fmt.Errorf("request changes on %s: %w: reopen it with `mill review reopen %s`; nothing was changed", id, ErrTaskRejected, id)
	case heldBy != "":
		return fmt.Errorf("request changes on %s: %w by the rejected dependency %s: run `mill review reopen %s` to release it; nothing was changed", id, ErrTaskHeld, heldBy, heldBy)
	}
	if err := s.appendEventTx(ctx, tx, "attempt-findings", g, id,
		map[string]any{"attempt": attempt, "findings": findings}); err != nil {
		return err
	}
	if _, _, err := s.setTaskStatusTx(ctx, tx, id, TaskPending, "", reason, statusOpts{sentBack: sentBack}); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		TaskStatusData{Status: TaskPending, Reason: reason, SentBack: sentBack}); err != nil {
		return err
	}
	if err := s.clearApprovalTx(ctx, tx, g, id, "changes requested: "+reason); err != nil {
		return err
	}
	if extra != nil {
		kind := extra.kind
		if err := s.appendEventTx(ctx, tx, kind, g, id, extra.data); err != nil {
			return fmt.Errorf("request changes on %s: %w", id, err)
		}
	}
	return tx.Commit()
}

// KeepApproval moves the approval of a verified task to attempt without a new review, with a
// task-approval-kept event naming reason: the attempts since the approval (a fixer that
// changed no file) left the approved code as it was. A task without an approval gets one
// back. A task in any other status is refused and left unchanged.
func (s *Store) KeepApproval(ctx context.Context, id string, attempt int, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("keep the approval of %s: %w", id, err)
	}
	defer tx.Rollback()
	var status, g string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, COALESCE(goal_id, ''), repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &g, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("keep the approval of %s: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err
	}
	if status != TaskVerified {
		return fmt.Errorf("keep the approval of %s: it is %s, not verified: only a verified task keeps an approval", id, status)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET approved_at = COALESCE(approved_at, ?), approved_attempt = ? WHERE id = ?`,
		s.ts(), attempt, id); err != nil {
		return fmt.Errorf("keep the approval of %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-approval-kept", g, id, map[string]any{"attempt": attempt, "reason": reason}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("keep the approval of %s: %w", id, err)
	}
	return nil
}
