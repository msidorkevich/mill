package store

import (
	"context"
	"encoding/json"
	"errors"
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

// The derived reasons of an approved task whose recorded reason was answered, or that was
// restacked or gated after its approval: the first until its gate passed at its head.
const (
	waitingForGate = "publishes after its restacked branch is re-checked"
	waitingForPass = "publishes when a keeper pass or `mill sync` next reaches it"
)

// approvalWaitingBatch bounds the ids per query, below SQLite's limit on host parameters.
const approvalWaitingBatch = 400

// approvedAmong returns those of ids (at most approvalWaitingBatch, not empty) that are
// verified and approved: the tasks of the approval queue.
func (s *Store) approvedAmong(ctx context.Context, ids []string) ([]string, error) {
	in, inArgs := sqlIn(ids)
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM tasks WHERE status = ? AND approved_at IS NOT NULL AND id IN `+in,
		append([]any{TaskVerified}, inArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("read the approved tasks: %w", err)
	}
	defer rows.Close()
	var approved []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("read the approved tasks: %w", err)
		}
		approved = append(approved, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the approved tasks: %w", err)
	}
	return approved, nil
}

// sqlIn is the "(?, ?, ...)" of an IN over vs (not empty), with its arguments.
func sqlIn(vs []string) (string, []any) {
	args := make([]any, len(vs))
	for i, v := range vs {
		args[i] = v
	}
	return "(?" + strings.Repeat(", ?", len(vs)-1) + ")", args
}

// newestApprovalEvents returns, for each of ids (at most approvalWaitingBatch, not empty), the
// newest event that records, ends or moves its waiting reason.
func (s *Store) newestApprovalEvents(ctx context.Context, ids []string) ([]Event, error) {
	kinds := append([]string{approvalWaitingKind}, approvalWaitingEnds...)
	inIDs, args := sqlIn(ids)
	inKinds, kindArgs := sqlIn(append(kinds, approvalWaitingMoves...))
	evs, err := s.queryEvents(ctx, `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data FROM events
		WHERE seq IN (SELECT MAX(seq) FROM events WHERE task_id IN `+inIDs+` AND kind IN `+inKinds+` GROUP BY task_id)`,
		append(args, kindArgs...)...)
	if err != nil {
		return nil, fmt.Errorf("read the approval events: %w", err)
	}
	return evs, nil
}

// lastSeqOfKinds is the seq of the newest event of one of kinds of each of ids; tasks without
// one are left out.
func (s *Store) lastSeqOfKinds(ctx context.Context, ids []string, kinds ...string) (map[string]int64, error) {
	out := map[string]int64{}
	for start := 0; start < len(ids); start += approvalWaitingBatch {
		inIDs, args := sqlIn(ids[start:min(start+approvalWaitingBatch, len(ids))])
		inKinds, kindArgs := sqlIn(kinds)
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

// typedApprovalWait is the wait of an approved task: the recorded one in force, or, with
// derived set, a WaitPass that stands for a recorded one that was answered.
type typedApprovalWait struct {
	wait    Wait
	derived bool
}

// RecordApprovalWait records why the approved task taskID waits in the approval queue (a
// task-approval-waiting event of attempt): w, with its text as the reason and its tasks as
// waits_for, only when w differs from the recorded wait still in force (a derived one is not).
// It reports whether it recorded one.
func (s *Store) RecordApprovalWait(ctx context.Context, taskID string, attempt int, w Wait) (bool, error) {
	if !slices.Contains(waitKinds, w.Kind) {
		return false, fmt.Errorf("record why %s waits: unknown wait kind %q; use one of %s", taskID, w.Kind, strings.Join(waitKinds, ", "))
	}
	if _, err := s.GetTask(ctx, taskID); err != nil {
		return false, err
	}
	m, err := s.typedApprovalWaits(ctx, []string{taskID})
	if err != nil {
		return false, err
	}
	if cur, ok := m[taskID]; ok && !cur.derived && cur.wait.Equal(w) {
		return false, nil
	}
	goalID, _ := SplitTaskID(taskID)
	if _, err := s.AppendEvent(ctx, "task-approval-waiting", goalID, taskID,
		TaskApprovalWaitingData{Attempt: attempt, Reason: w.Text(), WaitsFor: w.Tasks, Wait: &w}); err != nil {
		return false, fmt.Errorf("record why %s waits: %w", taskID, err)
	}
	return true, nil
}

// ApprovalWaits returns what each of the approved tasks ids waits on in the approval queue;
// unknown ids and tasks with nothing to show are left out. A task has nothing to show when it is
// not verified and approved, when a new approval, a cleared approval, a publish, a landing or a
// status change is the newest of its events, or when there is no such event. A recorded wait is
// answered, and a WaitPass derived from the task's branch stands for it, once the task was
// restacked or gated, or a task the wait names was published. It is still returned once a task
// it names landed, so that the caller can see that the reference is gone. The WaitPass of a task
// whose gate has not passed at its head has Detail WaitDetailRestacked.
func (s *Store) ApprovalWaits(ctx context.Context, ids []string) (map[string]Wait, error) {
	out := map[string]Wait{}
	for start := 0; start < len(ids); start += approvalWaitingBatch {
		m, err := s.typedApprovalWaits(ctx, ids[start:min(start+approvalWaitingBatch, len(ids))])
		if err != nil {
			return nil, err
		}
		for id, w := range m {
			out[id] = w.wait
		}
	}
	return out, nil
}

// typedApprovalWaits is ApprovalWaits for at most approvalWaitingBatch ids (not empty).
func (s *Store) typedApprovalWaits(ctx context.Context, ids []string) (map[string]typedApprovalWait, error) {
	out := map[string]typedApprovalWait{}
	approved, err := s.approvedAmong(ctx, ids)
	if err != nil || len(approved) == 0 {
		return out, err
	}
	evs, err := s.newestApprovalEvents(ctx, approved)
	if err != nil {
		return nil, err
	}
	recorded := map[string]Wait{}
	seqs := map[string]int64{}
	var named, answered []string
	for _, e := range evs {
		if slices.Contains(approvalWaitingMoves, e.Kind) {
			answered = append(answered, e.TaskID)
		}
		if e.Kind != approvalWaitingKind {
			continue
		}
		w, ok, err := recordedApprovalWait(e)
		if err != nil {
			return nil, err
		}
		if ok {
			recorded[e.TaskID], seqs[e.TaskID] = w, e.Seq
			named = append(named, w.Tasks...)
		}
	}
	landed, err := s.lastSeqOfKinds(ctx, named, "task-landed")
	if err != nil {
		return nil, err
	}
	published, err := s.lastSeqOfKinds(ctx, named, "task-published")
	if err != nil {
		return nil, err
	}
	for id, w := range recorded {
		after := func(m map[string]int64) bool {
			return slices.ContainsFunc(w.Tasks, func(n string) bool { return m[n] > seqs[id] })
		}
		// A landing outranks a publish: the caller has to see the reference that is gone.
		if !after(landed) && after(published) {
			answered = append(answered, id)
		} else {
			out[id] = typedApprovalWait{wait: w}
		}
	}
	if len(answered) == 0 {
		return out, nil
	}
	derived, err := s.derivedWaiting(ctx, answered)
	if err != nil {
		return nil, err
	}
	for id, reason := range derived {
		w := Wait{Kind: WaitPass}
		if reason == waitingForGate {
			w.Detail = WaitDetailRestacked
		}
		out[id] = typedApprovalWait{wait: w, derived: true}
	}
	return out, nil
}

// recordedApprovalWait reads the wait of the task-approval-waiting event e. An event without
// one (an older mill wrote it) is a wait for the publish of its waits_for tasks, or for the next
// pass when it names none; its text is not parsed. It reports false for an event with neither a
// wait nor a reason, which records that there is nothing to show.
func recordedApprovalWait(e Event) (Wait, bool, error) {
	var d TaskApprovalWaitingData
	err := json.Unmarshal(e.Data, &d)
	if err == nil && d.Wait != nil && d.Wait.Kind == "" {
		err = errors.New("its wait has no kind")
	}
	switch {
	case err != nil:
		return Wait{}, false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", approvalWaitingKind, e.Seq, e.TaskID, err)
	case d.Wait != nil:
		return *d.Wait, true, nil
	case d.Reason == "":
		return Wait{}, false, nil
	case len(d.WaitsFor) > 0:
		return Wait{Kind: WaitParent, For: WaitForPublish, Tasks: d.WaitsFor}, true, nil
	}
	return Wait{Kind: WaitPass}, true, nil
}
