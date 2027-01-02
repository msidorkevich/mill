package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
)

// Errors AddLoopDependency returns, one for each reason it refuses; nothing is changed.
var (
	// ErrLoopDependencyOtherGoal: the dependency is not a task of the task's goal.
	ErrLoopDependencyOtherGoal = errors.New("the dependency is not a task of the same goal")
	// ErrLoopDependencyOtherRepo: the dependency belongs to another repository.
	ErrLoopDependencyOtherRepo = errors.New("the dependency belongs to another repository")
	// ErrLoopDependencyNotDone: the dependency is neither verified nor published.
	ErrLoopDependencyNotDone = errors.New("the dependency is not verified or published")
	// ErrLoopDependencyNotBlocked: the task is not blocked.
	ErrLoopDependencyNotBlocked = errors.New("the task is not blocked")
	// ErrLoopDependencyUsed: the task already had a loop-fixing dependency added once.
	ErrLoopDependencyUsed = errors.New("the task already had a loop dependency added")
	// ErrLoopDependencyExists: the task already depends on the dependency.
	ErrLoopDependencyExists = errors.New("the task already depends on the dependency")
	// ErrDependencyCycle: the new dependency would create a dependency cycle.
	ErrDependencyCycle = errors.New("the dependency would create a dependency cycle")
)

// AddLoopDependency makes the blocked task taskID depend on depID, the task that owns files
// the task looped on, sets taskID pending with reason and records a task-status and a
// loop-dependency-added event, in one transaction. It is allowed once per task. Both tasks
// must be in the same goal and repository, depID must be verified or published (published,
// ci-green, ci-red, mergeable), taskID must not depend on depID yet and the new edge must not create a
// cycle. Each refusal returns its own exported error and changes nothing.
func (s *Store) AddLoopDependency(ctx context.Context, taskID, depID string, files []string, reason string) error {
	goalID, _ := SplitTaskID(taskID)
	if goalID == "" {
		return fmt.Errorf("task %s is not a goal task: only goal tasks have dependencies", taskID)
	}
	if depID == taskID {
		return fmt.Errorf("task %s cannot depend on itself: %w", taskID, ErrDependencyCycle)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("add loop dependency to %s: %w", taskID, err)
	}
	defer tx.Rollback()

	var status string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, repo_root, repo_remote FROM tasks WHERE id = ? AND goal_id = ?`,
		taskID, goalID).Scan(&status, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("add loop dependency to %s: %w", taskID, err)
	}
	if err := s.otherRepo("task", taskID, repo); err != nil {
		return err
	}

	var depStatus, depGoal string
	var depRepo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, COALESCE(goal_id, ''), repo_root, repo_remote FROM tasks WHERE id = ?`,
		depID).Scan(&depStatus, &depGoal, &depRepo.Root, &depRepo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("dependency %s: %w", depID, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("add loop dependency to %s: read dependency %s: %w", taskID, depID, err)
	}
	if depGoal != goalID {
		return fmt.Errorf("cannot make %s depend on %s: %w %s", taskID, depID, ErrLoopDependencyOtherGoal, goalID)
	}
	if depRepo != repo {
		return fmt.Errorf("cannot make %s (repository %q) depend on %s (repository %q): %w",
			taskID, repo.Root, depID, depRepo.Root, ErrLoopDependencyOtherRepo)
	}
	if depStatus != TaskVerified && !IsPublished(depStatus) {
		return fmt.Errorf("cannot make %s depend on %s: it is %s: %w; wait until it is verified",
			taskID, depID, depStatus, ErrLoopDependencyNotDone)
	}
	if status != TaskBlocked {
		return fmt.Errorf("cannot add a loop dependency to %s: it is %s: %w", taskID, status, ErrLoopDependencyNotBlocked)
	}

	var used int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE task_id = ? AND kind = 'loop-dependency-added'`,
		taskID).Scan(&used); err != nil {
		return fmt.Errorf("add loop dependency to %s: read its events: %w", taskID, err)
	}
	if used > 0 {
		return fmt.Errorf("cannot add a loop dependency to %s: %w; resolve the loop by hand", taskID, ErrLoopDependencyUsed)
	}

	// The goal's dependency graph, each task's dependencies in insertion order.
	graph := map[string][]string{}
	rows, err := tx.QueryContext(ctx, `SELECT d.task_id, d.depends_on FROM deps d
		JOIN tasks t ON t.id = d.task_id WHERE t.goal_id = ? ORDER BY d.rowid`, goalID)
	if err != nil {
		return fmt.Errorf("add loop dependency to %s: %w", taskID, err)
	}
	for rows.Next() {
		var from, to string
		if err := rows.Scan(&from, &to); err != nil {
			rows.Close()
			return fmt.Errorf("add loop dependency to %s: %w", taskID, err)
		}
		graph[from] = append(graph[from], to)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("add loop dependency to %s: %w", taskID, err)
	}
	rows.Close()
	for _, d := range graph[taskID] {
		if d == depID {
			return fmt.Errorf("cannot make %s depend on %s: %w", taskID, depID, ErrLoopDependencyExists)
		}
	}
	graph[taskID] = append(append([]string{}, graph[taskID]...), depID)
	if cyc := findCycleFrom(graph, taskID); cyc != nil {
		for i, id := range cyc {
			_, cyc[i] = SplitTaskID(id)
		}
		return fmt.Errorf("cannot make %s depend on %s: %w: %s", taskID, depID, ErrDependencyCycle, strings.Join(cyc, " -> "))
	}

	if _, err := tx.ExecContext(ctx, `INSERT INTO deps (task_id, depends_on) VALUES (?, ?)`, taskID, depID); err != nil {
		return fmt.Errorf("add dependency %s -> %s: %w", taskID, depID, err)
	}
	if _, _, err := s.setTaskStatusTx(ctx, tx, taskID, TaskPending, "", reason,
		statusOpts{clearApprovalOnPending: true, approvalReason: "task set pending: " + reason}); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE goals SET updated_at = ? WHERE id = ?`, s.ts(), goalID); err != nil {
		return fmt.Errorf("add loop dependency to %s: %w", taskID, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-status", goalID, taskID,
		map[string]string{"status": TaskPending, "phase": "", "reason": reason}); err != nil {
		return err
	}
	if files == nil {
		files = []string{}
	}
	if err := s.appendEventTx(ctx, tx, "loop-dependency-added", goalID, taskID,
		LoopDependencyAddedData{Dependency: depID, Files: files}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("add loop dependency to %s: %w", taskID, err)
	}
	return nil
}
