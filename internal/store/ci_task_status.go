package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ciTaskStatus returns the task status a final CI state gives a published task, or "" when
// state is not final.
func ciTaskStatus(state string) string {
	switch state {
	case "success":
		return TaskCIGreen
	case "failure":
		return TaskCIRed
	}
	return ""
}

// SetCIStatus sets published task id (see IsPublished) to ci-green or ci-red from the CI
// result state ("success" or "failure") of commit sha, records a task-status event and
// returns true. It changes nothing and returns false without an error when the task already
// has that status or is not published, when state is success and the task is mergeable (which
// already means green CI), when sha is not the published head of its branch, or when state is
// not final. The check and the write share one transaction, so a task published again, landed
// or sent back meanwhile never gets a status from an older head. The task's approval is kept.
func (s *Store) SetCIStatus(ctx context.Context, id, sha, state string) (changed bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("set CI status of task %s: %w", id, err)
	}
	defer tx.Rollback()
	var from, published string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT t.status, COALESCE(b.published_sha, ''), t.repo_root, t.repo_remote
		FROM tasks t LEFT JOIN branches b ON b.task_id = t.id WHERE t.id = ?`, id).
		Scan(&from, &published, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("set CI status of task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("set CI status of task %s: read its status: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return false, err
	}
	to := ciTaskStatus(state)
	if to == "" || to == from || !IsPublished(from) || sha == "" || sha != published {
		return false, nil
	}
	if from == TaskMergeable && to == TaskCIGreen {
		return false, nil
	}
	_, g, err := s.setTaskStatusTx(ctx, tx, id, to, "", "", statusOpts{})
	if err != nil {
		return false, err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": to, "phase": "", "reason": ""}); err != nil {
		return false, err
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("set CI status of task %s: %w", id, err)
	}
	return true, nil
}
