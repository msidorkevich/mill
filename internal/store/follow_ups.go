package store

import (
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// FollowUp is a non-blocking verifier finding of a task: Attempt is the latest attempt that
// reported it, Line its line in that attempt (0 when none), At when that attempt's event was
// written. A finding is identified by its task, file and issue.
type FollowUp struct {
	TaskID  string    `json:"task_id"`
	Attempt int       `json:"attempt"`
	File    string    `json:"file,omitempty"`
	Line    int       `json:"line,omitempty"`
	Issue   string    `json:"issue"`
	At      time.Time `json:"at"`
}

// followUpFinding is the part of a verifier finding GoalFollowUps reads.
type followUpFinding struct {
	File  string `json:"file"`
	Line  int    `json:"line"`
	Issue string `json:"issue"`
}

// RecordFollowUps appends a verifier-follow-up event for task taskID at attempt, with the
// findings the verifier reported that do not block the verdict. findings is marshalled as
// JSON. A task that does not exist, or belongs to another repository, is an error.
func (s *Store) RecordFollowUps(ctx context.Context, taskID string, attempt int, findings any) error {
	if taskID == "" {
		return fmt.Errorf("record follow-ups: the task id is empty; pass the id of the task the verifier reviewed")
	}
	raw, err := json.Marshal(findings)
	if err != nil {
		return fmt.Errorf("record follow-ups of %s: marshal the findings: %w", taskID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record follow-ups of %s: %w", taskID, err)
	}
	defer tx.Rollback()
	if err := s.taskRepoTx(ctx, tx, taskID); err != nil {
		return fmt.Errorf("record follow-ups of %s: %w", taskID, err)
	}
	data := VerifierFollowUpData{Attempt: attempt, Findings: raw}
	if err := s.appendEventTx(ctx, tx, "verifier-follow-up", "", taskID, data); err != nil {
		return fmt.Errorf("record follow-ups of %s: %w", taskID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record follow-ups of %s: %w", taskID, err)
	}
	return nil
}

// GoalFollowUps returns the follow-ups recorded for the tasks of goalID, in task (plan) order
// and, within a task, oldest first. A finding that several attempts of a task reported is
// listed once, at its first position, with the latest attempt's attempt, line and time.
// A goal without follow-ups returns an empty, non-nil slice. A verifier-follow-up event that
// cannot be decoded is an error naming its seq and task; it changes nothing.
func (s *Store) GoalFollowUps(ctx context.Context, goalID string) ([]FollowUp, error) {
	events, err := s.queryEvents(ctx, `SELECT e.seq, e.at, e.kind, COALESCE(e.goal_id, ''), COALESCE(e.task_id, ''), e.data
		FROM events e JOIN tasks t ON t.id = e.task_id
		WHERE e.kind = ? AND t.goal_id = ? ORDER BY t.rowid, e.seq`, "verifier-follow-up", goalID)
	if err != nil {
		return nil, fmt.Errorf("read the follow-ups of goal %s: %w; check the store is readable", goalID, err)
	}
	out := []FollowUp{}
	index := map[[3]string]int{}
	for _, e := range events {
		var d VerifierFollowUpData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return nil, fmt.Errorf("follow-up event %d of task %s is corrupt: %w; repair or remove that event before reading the follow-ups of goal %s", e.Seq, e.TaskID, err, goalID)
		}
		var findings []followUpFinding
		if err := json.Unmarshal(d.Findings, &findings); err != nil {
			return nil, fmt.Errorf("follow-up event %d of task %s has bad findings: %w; repair or remove that event before reading the follow-ups of goal %s", e.Seq, e.TaskID, err, goalID)
		}
		for _, f := range findings {
			u := FollowUp{TaskID: e.TaskID, Attempt: d.Attempt, File: f.File, Line: f.Line, Issue: f.Issue, At: e.At}
			key := [3]string{e.TaskID, f.File, f.Issue}
			if i, ok := index[key]; ok {
				out[i] = u
				continue
			}
			index[key] = len(out)
			out = append(out, u)
		}
	}
	return out, nil
}
