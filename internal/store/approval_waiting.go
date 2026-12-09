package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// approvalWaitingKind records why a queued approval cannot publish yet.
const approvalWaitingKind = "task-approval-waiting"

// approvalWaitingEnds are the event kinds that end a recorded waiting reason: a new
// approval, the approval cleared, the task published or landed, or any status change.
var approvalWaitingEnds = []string{"task-approved", "task-approval-cleared", "task-published", "task-landed", "task-status"}

// approvalWaitingBatch bounds the ids per query, below SQLite's limit on host parameters.
const approvalWaitingBatch = 400

// ApprovalWaitingReason returns why the approved task taskID waits in the approval queue:
// the reason of its newest task-approval-waiting event. It returns "" when the task is not
// verified and approved, when a new approval, a cleared approval, a publish, a landing or a
// status change came after that event, or when there is no such event.
func (s *Store) ApprovalWaitingReason(ctx context.Context, taskID string) (string, error) {
	t, err := s.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	if t.Status != TaskVerified || !t.Approved {
		return "", nil
	}
	m, err := s.approvalWaitingReasons(ctx, []string{taskID})
	if err != nil {
		return "", err
	}
	return m[taskID], nil
}

// ApprovalWaitingReasons is ApprovalWaitingReason for many tasks at once. Only the ids with a
// non-empty reason are in the map; unknown ids are left out.
func (s *Store) ApprovalWaitingReasons(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for start := 0; start < len(ids); start += approvalWaitingBatch {
		chunk := ids[start:min(start+approvalWaitingBatch, len(ids))]
		q := `SELECT id FROM tasks WHERE status = ? AND approved_at IS NOT NULL AND id IN (?` +
			strings.Repeat(", ?", len(chunk)-1) + `)`
		args := []any{TaskVerified}
		for _, id := range chunk {
			args = append(args, id)
		}
		rows, err := s.db.QueryContext(ctx, q, args...)
		if err != nil {
			return nil, fmt.Errorf("read the approved tasks: %w", err)
		}
		var approved []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, fmt.Errorf("read the approved tasks: %w", err)
			}
			approved = append(approved, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the approved tasks: %w", err)
		}
		rows.Close()
		if len(approved) == 0 {
			continue
		}
		m, err := s.approvalWaitingReasons(ctx, approved)
		if err != nil {
			return nil, err
		}
		for id, r := range m {
			out[id] = r
		}
	}
	return out, nil
}

// approvalWaitingReasons reads the waiting reasons of ids (at most approvalWaitingBatch)
// from their events alone, in one query; the caller checks the tasks are verified and
// approved.
func (s *Store) approvalWaitingReasons(ctx context.Context, ids []string) (map[string]string, error) {
	kinds := append([]string{approvalWaitingKind}, approvalWaitingEnds...)
	q := `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data FROM events
		WHERE task_id IN (?` + strings.Repeat(", ?", len(ids)-1) + `)
		AND kind IN (?` + strings.Repeat(", ?", len(kinds)-1) + `) ORDER BY seq DESC`
	var args []any
	for _, id := range ids {
		args = append(args, id)
	}
	for _, k := range kinds {
		args = append(args, k)
	}
	evs, err := s.queryEvents(ctx, q, args...)
	if err != nil {
		return nil, fmt.Errorf("read the approval events: %w", err)
	}
	out := map[string]string{}
	decided := map[string]bool{}
	for _, e := range evs {
		if decided[e.TaskID] {
			continue
		}
		decided[e.TaskID] = true
		if e.Kind != approvalWaitingKind {
			continue
		}
		var d TaskApprovalWaitingData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return nil, fmt.Errorf("corrupt %s event %d of %s: %w", approvalWaitingKind, e.Seq, e.TaskID, err)
		}
		if d.Reason != "" {
			out[e.TaskID] = d.Reason
		}
	}
	return out, nil
}

// RecordApprovalWaiting records why the approved task taskID waits in the approval queue
// (a task-approval-waiting event of attempt), only when reason differs from the reason it
// waits for now. It reports whether it recorded one.
func (s *Store) RecordApprovalWaiting(ctx context.Context, taskID string, attempt int, reason string) (bool, error) {
	cur, err := s.ApprovalWaitingReason(ctx, taskID)
	if err != nil {
		return false, err
	}
	if cur == reason {
		return false, nil
	}
	goalID, _ := SplitTaskID(taskID)
	if _, err := s.AppendEvent(ctx, "task-approval-waiting", goalID, taskID,
		TaskApprovalWaitingData{Attempt: attempt, Reason: reason}); err != nil {
		return false, fmt.Errorf("record why %s waits: %w", taskID, err)
	}
	return true, nil
}
