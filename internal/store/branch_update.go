package store

import (
	"context"
	"database/sql"
	"fmt"
)

// Field-scoped updates of a task's branch row. Each writes only the columns its path changes,
// so a process that read the row earlier never erases what another process wrote since: above
// all the published commit (published_ref, published_sha), which only an explicit
// UnpublishBranch clears.

// SetBranchGate records that the gate passed at gateSHA on task id's branch, which is no
// longer flaky then.
func (s *Store) SetBranchGate(ctx context.Context, id, gateSHA string) error {
	return s.updateBranch(ctx, id, "record the gate result", `UPDATE branches SET gate_sha = ?, flaky_sha = '', updated_at = ? WHERE task_id = ?`,
		gateSHA, s.ts(), id)
}

// SetBranchPublished records that task id's branch was published as ref at sha. An empty ref
// or sha is refused: clearing the published commit is UnpublishBranch's.
func (s *Store) SetBranchPublished(ctx context.Context, id, ref, sha string) error {
	if ref == "" || sha == "" {
		return fmt.Errorf("record the publish of %s: the ref (%q) and commit (%q) must both be set", id, ref, sha)
	}
	return s.updateBranch(ctx, id, "record the publish", `UPDATE branches SET published_ref = ?, published_sha = ?, updated_at = ? WHERE task_id = ?`,
		ref, sha, s.ts(), id)
}

// UnpublishBranch clears the published commit of task id's branch: the only write that does.
func (s *Store) UnpublishBranch(ctx context.Context, id string) error {
	return s.updateBranch(ctx, id, "clear the published commit", `UPDATE branches SET published_ref = '', published_sha = '', updated_at = ? WHERE task_id = ?`,
		s.ts(), id)
}

// SetBranchHead records where task id's branch now stands after a restack (or the restore of
// one): its base, base commit, start, head and the commit its gate last passed at, all from b.
// Its name, worktree and published commit are left as they are. Recording the values the row
// already has (the restore of a move that failed) leaves its updated_at as it is.
func (s *Store) SetBranchHead(ctx context.Context, b Branch) error {
	return s.updateBranch(ctx, b.TaskID, "record the new head", `UPDATE branches SET base = ?, base_sha = ?, start_sha = ?, head_sha = ?,
		gate_sha = ?, updated_at = CASE WHEN base = ? AND base_sha = ? AND start_sha = ? AND head_sha = ? AND gate_sha = ?
		THEN updated_at ELSE ? END WHERE task_id = ?`,
		b.Base, b.BaseSHA, b.StartSHA, b.HeadSHA, b.GateSHA,
		b.Base, b.BaseSHA, b.StartSHA, b.HeadSHA, b.GateSHA, s.ts(), b.TaskID)
}

// SetBranchBase records that task id's branch is based on base at baseSHA (its head unchanged).
func (s *Store) SetBranchBase(ctx context.Context, id, base, baseSHA string) error {
	return s.updateBranch(ctx, id, "record the base", `UPDATE branches SET base = ?, base_sha = ?, updated_at = ? WHERE task_id = ?`,
		base, baseSHA, s.ts(), id)
}

// updateBranch runs the update query of task id's branch row; a missing row is an error.
func (s *Store) updateBranch(ctx context.Context, id, what, query string, args ...any) error {
	res, err := s.db.ExecContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("%s of %s: %w", what, id, err)
	}
	return branchUpdated(res, id, what)
}

func branchUpdated(res sql.Result, id, what string) error {
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s of %s: %w", what, id, err)
	}
	if n == 0 {
		return fmt.Errorf("%s of %s: the task has no branch row: %w", what, id, ErrNotFound)
	}
	return nil
}
