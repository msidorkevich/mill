package store

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/msidorkevich/mill/internal/prurl"
)

// Hook events whose successful output can carry a task's PR URL (hook.EventPublish and
// hook.EventUpdate; the store cannot import hook).
const (
	hookEventPublish = "publish"
	hookEventUpdate  = "update"
)

// RecordTaskPublished appends task id's task-published event and records d.Onto as its
// branch's published_onto in the same transaction. A missing branch row is an error.
func (s *Store) RecordTaskPublished(ctx context.Context, goalID, id string, d TaskPublishedData) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE branches SET published_onto = ?, updated_at = ? WHERE task_id = ?`, d.Onto, s.ts(), id)
	if err != nil {
		return fmt.Errorf("record the published base of %s: %w", id, err)
	}
	if err := branchUpdated(res, id, "record the published base"); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-published", goalID, id, d); err != nil {
		return err
	}
	return tx.Commit()
}

// RecordHookRun appends a hook-run event for the run d of goalID's (or task taskID's) hook.
// When the run is a successful (exit 0, not timed out) publish or update run of a task and
// its output carries a URL, the URL becomes the task branch's pr_url in the same transaction;
// a run without one leaves pr_url as it is. A task without a branch row is then an error.
func (s *Store) RecordHookRun(ctx context.Context, goalID, taskID string, d HookRunData) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	data := map[string]any{
		"event":       d.Event,
		"command":     d.Command,
		"exit_code":   d.ExitCode,
		"duration_ms": d.DurationMS,
		"output_tail": d.OutputTail,
		"timed_out":   d.TimedOut,
	}
	if d.Error != "" {
		data["error"] = d.Error
	}
	if err := s.appendEventTx(ctx, tx, "hook-run", goalID, taskID, data); err != nil {
		return err
	}
	if u := runPRURL(d); u != "" && taskID != "" {
		res, err := tx.ExecContext(ctx, `UPDATE branches SET pr_url = ?, updated_at = ? WHERE task_id = ?`, u, s.ts(), taskID)
		if err != nil {
			return fmt.Errorf("record the PR URL of %s: %w", taskID, err)
		}
		if err := branchUpdated(res, taskID, "record the PR URL "+u); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// runPRURL is the PR URL the hook run d printed: the last URL in its output when it is a
// successful publish or update run; "" otherwise.
func runPRURL(d HookRunData) string {
	if (d.Event != hookEventPublish && d.Event != hookEventUpdate) || d.ExitCode != 0 || d.TimedOut {
		return ""
	}
	return prurl.Parse(d.OutputTail)
}

// hookRunPRURL is runPRURL of a hook-run event's data; "" when the data is corrupt.
func hookRunPRURL(data []byte) string {
	var d HookRunData
	if err := json.Unmarshal(data, &d); err != nil {
		return ""
	}
	return runPRURL(d)
}
