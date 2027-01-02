package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// MarkReady records that the keeper marked the PR of task id ready for review at commit head:
// it appends a marked-ready event, unless the task already has one for head. When the task is
// ci-green and head is the published head of its branch, it also sets the task to mergeable,
// records a task-status event and returns true. Otherwise it leaves the status as it is and
// returns false; the marked-ready event is still recorded, because the forge was told. The
// checks and the writes share one transaction, so a task published again meanwhile never becomes
// mergeable from an older head. A second call for the same head changes nothing. The task's
// approval is kept.
func (s *Store) MarkReady(ctx context.Context, id, head string) (changed bool, err error) {
	if head == "" {
		return false, fmt.Errorf("mark task %s ready: the head commit is empty; pass the commit its PR was marked ready at", id)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("mark task %s ready: %w", id, err)
	}
	defer tx.Rollback()
	var from, goalID, published string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT t.status, COALESCE(t.goal_id, ''), COALESCE(b.published_sha, ''), t.repo_root, t.repo_remote
		FROM tasks t LEFT JOIN branches b ON b.task_id = t.id WHERE t.id = ?`, id).
		Scan(&from, &goalID, &published, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("mark task %s ready: %w", id, ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("mark task %s ready: read its status: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return false, err
	}
	marked, err := markedReadyTx(ctx, tx, id, head)
	if err != nil {
		return false, err
	}
	if !marked {
		if err := s.appendEventTx(ctx, tx, "marked-ready", goalID, id, MarkedReadyData{Head: head}); err != nil {
			return false, fmt.Errorf("mark task %s ready: %w", id, err)
		}
	}
	if from == TaskCIGreen && head == published {
		if _, _, err := s.setTaskStatusTx(ctx, tx, id, TaskMergeable, "", "", statusOpts{}); err != nil {
			return false, fmt.Errorf("mark task %s ready: %w", id, err)
		}
		if err := s.appendEventTx(ctx, tx, "task-status", goalID, id,
			map[string]string{"status": TaskMergeable, "phase": "", "reason": ""}); err != nil {
			return false, fmt.Errorf("mark task %s ready: %w", id, err)
		}
		changed = true
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("mark task %s ready: %w", id, err)
	}
	return changed, nil
}

// markedReadyTx reports whether task id has a marked-ready event for commit head.
func markedReadyTx(ctx context.Context, tx *sql.Tx, id, head string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT seq, data FROM events WHERE task_id = ? AND kind = 'marked-ready' ORDER BY seq`, id)
	if err != nil {
		return false, fmt.Errorf("read the marked-ready events of task %s: %w", id, err)
	}
	defer rows.Close()
	found := false
	for rows.Next() {
		var seq int64
		var data string
		if err := rows.Scan(&seq, &data); err != nil {
			return false, fmt.Errorf("read the marked-ready events of task %s: %w", id, err)
		}
		var d MarkedReadyData
		if err := json.Unmarshal([]byte(data), &d); err != nil {
			return false, fmt.Errorf("task %s: corrupt marked-ready event %d: %w; check the mill database", id, seq, err)
		}
		found = found || d.Head == head
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("read the marked-ready events of task %s: %w", id, err)
	}
	return found, nil
}
