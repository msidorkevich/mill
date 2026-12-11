package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
)

// approvalWaitingKind records why a queued approval cannot publish yet.
const approvalWaitingKind = "task-approval-waiting"

// approvalWaitingEnds are the event kinds that end a recorded waiting reason and leave nothing
// to show: a new approval, the approval cleared, the task published or landed, or any status
// change.
var approvalWaitingEnds = []string{"task-approved", "task-approval-cleared", "task-published", "task-landed", "task-status"}

// approvalWaitingMoves are the event kinds of the task that end a recorded waiting reason and
// leave a derived one (derivedWaiting): the task was restacked or its gate ran.
var approvalWaitingMoves = []string{"task-restacked", "task-gate"}

// approvalWaitingDone are the event kinds of a task a reason names (waits_for) that end it.
var approvalWaitingDone = []string{"task-published", "task-landed"}

// The derived reasons of an approved task whose recorded reason was answered, or that was
// restacked or gated after its approval: the first until its gate passed at its head.
const (
	waitingForGate = "publishes after its restacked branch is re-checked"
	waitingForPass = "publishes when a keeper pass or `mill sync` next reaches it"
)

// approvalWaitingBatch bounds the ids per query, below SQLite's limit on host parameters.
const approvalWaitingBatch = 400

// ApprovalWaitingReason returns why the approved task taskID waits in the approval queue:
// the reason of its newest task-approval-waiting event while it is in force. Once the task was
// restacked or gated, or a task the reason names was published or landed, it is a reason
// derived from the task's branch instead. It returns "" when the task is not verified and
// approved, when a new approval, a cleared approval, a publish, a landing or a status change
// is the newest of its events, or when there is no such event.
func (s *Store) ApprovalWaitingReason(ctx context.Context, taskID string) (string, error) {
	w, err := s.approvalWaitingOf(ctx, taskID)
	if err != nil {
		return "", err
	}
	if !w.answered {
		return w.reason, nil
	}
	m, err := s.derivedWaiting(ctx, []string{taskID})
	if err != nil {
		return "", err
	}
	return m[taskID], nil
}

// approvalWaitingOf is the approvalWaiting of task taskID, zero unless it is verified and
// approved.
func (s *Store) approvalWaitingOf(ctx context.Context, taskID string) (approvalWaiting, error) {
	t, err := s.GetTask(ctx, taskID)
	if err != nil {
		return approvalWaiting{}, err
	}
	if t.Status != TaskVerified || !t.Approved {
		return approvalWaiting{}, nil
	}
	m, err := s.approvalWaitings(ctx, []string{taskID})
	if err != nil {
		return approvalWaiting{}, err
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
		m, err := s.approvalWaitings(ctx, approved)
		if err != nil {
			return nil, err
		}
		var answered []string
		for id, w := range m {
			if w.answered {
				answered = append(answered, id)
			} else {
				out[id] = w.reason
			}
		}
		if len(answered) == 0 {
			continue
		}
		derived, err := s.derivedWaiting(ctx, answered)
		if err != nil {
			return nil, err
		}
		for id, r := range derived {
			out[id] = r
		}
	}
	return out, nil
}

// approvalWaiting is where an approved task stands in the approval queue: the recorded reason
// in force, or answered once that reason no longer holds (or the task was restacked or gated
// after its approval) and nothing refused its publish since.
type approvalWaiting struct {
	reason   string
	answered bool
}

// sqlIn is the "(?, ?, ...)" of an IN over vs (not empty), with its arguments.
func sqlIn(vs []string) (string, []any) {
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return "(?" + strings.Repeat(", ?", len(vs)-1) + ")", args
}

// approvalWaitings reads where ids (at most approvalWaitingBatch) stand from their newest
// events alone; the caller checks the tasks are verified and approved. Tasks with nothing to
// show are left out.
func (s *Store) approvalWaitings(ctx context.Context, ids []string) (map[string]approvalWaiting, error) {
	kinds := append([]string{approvalWaitingKind}, approvalWaitingEnds...)
	inIDs, args := sqlIn(ids)
	inKinds, kindArgs := sqlIn(append(kinds, approvalWaitingMoves...))
	evs, err := s.queryEvents(ctx, `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data FROM events
		WHERE seq IN (SELECT MAX(seq) FROM events WHERE task_id IN `+inIDs+` AND kind IN `+inKinds+` GROUP BY task_id)`,
		append(args, kindArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("read the approval events: %w", err)
	}
	out := map[string]approvalWaiting{}
	seqs := map[string]int64{}
	waitsFor := map[string][]string{}
	var named []string
	for _, e := range evs {
		if slices.Contains(approvalWaitingMoves, e.Kind) {
			out[e.TaskID] = approvalWaiting{answered: true}
		}
		if e.Kind != approvalWaitingKind {
			continue
		}
		var d TaskApprovalWaitingData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return nil, fmt.Errorf("corrupt %s event %d of %s: %w", approvalWaitingKind, e.Seq, e.TaskID, err)
		}
		if d.Reason != "" {
			out[e.TaskID] = approvalWaiting{reason: d.Reason}
			seqs[e.TaskID], waitsFor[e.TaskID] = e.Seq, d.WaitsFor
			named = append(named, d.WaitsFor...)
		}
	}
	done, err := s.lastApprovalWaitingDone(ctx, named)
	if err != nil {
		return nil, err
	}
	for id, names := range waitsFor {
		for _, n := range names {
			if done[n] > seqs[id] {
				out[id] = approvalWaiting{answered: true}
			}
		}
	}
	return out, nil
}

// lastApprovalWaitingDone is the seq of the newest publish or landing of each of ids; tasks
// without one are left out.
func (s *Store) lastApprovalWaitingDone(ctx context.Context, ids []string) (map[string]int64, error) {
	out := map[string]int64{}
	for start := 0; start < len(ids); start += approvalWaitingBatch {
		inIDs, args := sqlIn(ids[start:min(start+approvalWaitingBatch, len(ids))])
		inKinds, kindArgs := sqlIn(approvalWaitingDone)
		rows, err := s.db.QueryContext(ctx, `SELECT task_id, MAX(seq) FROM events
			WHERE task_id IN `+inIDs+` AND kind IN `+inKinds+` GROUP BY task_id`, append(args, kindArgs...)...)
		if err != nil {
			return nil, fmt.Errorf("read what the approved tasks wait for: %w", err)
		}
		for rows.Next() {
			var id string
			var seq int64
			if err := rows.Scan(&id, &seq); err != nil {
				rows.Close()
				return nil, fmt.Errorf("read what the approved tasks wait for: %w", err)
			}
			out[id] = seq
		}
		err = rows.Err()
		rows.Close()
		if err != nil {
			return nil, fmt.Errorf("read what the approved tasks wait for: %w", err)
		}
	}
	return out, nil
}

// derivedWaiting is the derived reason of each of ids (at most approvalWaitingBatch, not
// empty): whether its gate passed at its branch's head decides it.
func (s *Store) derivedWaiting(ctx context.Context, ids []string) (map[string]string, error) {
	out := map[string]string{}
	for _, id := range ids {
		out[id] = waitingForGate
	}
	inIDs, args := sqlIn(ids)
	rows, err := s.db.QueryContext(ctx, `SELECT task_id FROM branches
		WHERE head_sha <> '' AND gate_sha = head_sha AND task_id IN `+inIDs, args...)
	if err != nil {
		return nil, fmt.Errorf("read the gates of the approved tasks: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read the gates of the approved tasks: %w", err)
		}
		out[id] = waitingForPass
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the gates of the approved tasks: %w", err)
	}
	return out, nil
}

// RecordApprovalWaiting records why the approved task taskID waits in the approval queue
// (a task-approval-waiting event of attempt), and the tasks waitsFor the reason names, only
// when reason differs from the recorded reason still in force (a derived one is not). It
// reports whether it recorded one.
func (s *Store) RecordApprovalWaiting(ctx context.Context, taskID string, attempt int, reason string, waitsFor ...string) (bool, error) {
	cur, err := s.approvalWaitingOf(ctx, taskID)
	if err != nil {
		return false, err
	}
	if cur.reason == reason {
		return false, nil
	}
	goalID, _ := SplitTaskID(taskID)
	if _, err := s.AppendEvent(ctx, "task-approval-waiting", goalID, taskID,
		TaskApprovalWaitingData{Attempt: attempt, Reason: reason, WaitsFor: waitsFor}); err != nil {
		return false, fmt.Errorf("record why %s waits: %w", taskID, err)
	}
	return true, nil
}
