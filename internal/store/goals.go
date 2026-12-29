package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// Goal statuses.
const (
	GoalDraft    = "draft"
	GoalApproved = "approved"
	GoalRunning  = "running"
	GoalDone     = "done"
	GoalBlocked  = "blocked"
	GoalLanded   = "landed"  // every task has landed on the base branch
	GoalDropped  = "dropped" // every task was dropped
)

// GoalStatuses lists every valid goal status.
var GoalStatuses = []string{GoalDraft, GoalApproved, GoalRunning, GoalDone, GoalBlocked, GoalLanded, GoalDropped}

// GoalClosed reports whether a goal status is final: the goal landed or was dropped.
func GoalClosed(status string) bool { return status == GoalLanded || status == GoalDropped }

// Goal is a request broken into a plan.
type Goal struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Status string `json:"status"`
	Reason string `json:"reason,omitempty"`
	// Repo is the repository the goal belongs to (JSON repo_root and repo_remote).
	Repo
	Plan      json.RawMessage `json:"plan"`
	CreatedAt time.Time       `json:"created_at"`
	UpdatedAt time.Time       `json:"updated_at"`
}

// TaskID returns the full id of a goal's task: "g1/a".
func TaskID(goalID, local string) string { return goalID + "/" + local }

// SplitTaskID splits a full task id into goal and local parts; ids without a slash have no goal.
func SplitTaskID(id string) (goalID, local string) {
	i := strings.Index(id, "/")
	if i < 0 {
		return "", id
	}
	return id[:i], id[i+1:]
}

// appendEventTx appends an event through tx. The store has one connection, so code inside a
// transaction must not use s.db or s.AppendEvent.
func (s *Store) appendEventTx(ctx context.Context, tx *sql.Tx, kind, goalID, taskID string, data any) error {
	payload := []byte("{}")
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return fmt.Errorf("marshal event data: %w", err)
		}
		payload = b
	}
	if _, err := tx.ExecContext(ctx,
		`INSERT INTO events (at, kind, goal_id, task_id, data) VALUES (?, ?, ?, ?, ?)`,
		s.ts(), kind, nullable(goalID), nullable(taskID), string(payload)); err != nil {
		return fmt.Errorf("append event %s: %w", kind, err)
	}
	return nil
}

func planOrEmpty(p json.RawMessage) string {
	if len(p) == 0 {
		return "{}"
	}
	return string(p)
}

// CreateGoal stores a new draft goal with the next id (g1, g2, ...) and records goal-created.
// Ids of deleted goals are not reused, so their events never mix with a new goal's.
func (s *Store) CreateGoal(ctx context.Context, title string, p json.RawMessage) (Goal, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Goal{}, err
	}
	defer tx.Rollback()
	id, err := s.createGoalTx(ctx, tx, title, p)
	if err != nil {
		return Goal{}, err
	}
	if err := tx.Commit(); err != nil {
		return Goal{}, fmt.Errorf("create goal %s: %w", id, err)
	}
	return s.GetGoal(ctx, id)
}

// createGoalTx is CreateGoal inside tx; it returns the new goal's id.
func (s *Store) createGoalTx(ctx context.Context, tx *sql.Tx, title string, p json.RawMessage) (string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM goals UNION SELECT id FROM deleted_goals`)
	if err != nil {
		return "", err
	}
	max := 0
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return "", err
		}
		if n, err := strconv.Atoi(strings.TrimPrefix(id, "g")); err == nil && strings.HasPrefix(id, "g") && n > max {
			max = n
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return "", err
	}
	rows.Close()

	id := "g" + strconv.Itoa(max+1)
	now := s.ts()
	if _, err := tx.ExecContext(ctx, `INSERT INTO goals (id, title, status, plan, repo_root, repo_remote, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?)`, id, title, GoalDraft, planOrEmpty(p), s.repo.Root, s.repo.Remote, now, now); err != nil {
		return "", fmt.Errorf("create goal %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "goal-created", id, "", map[string]string{"title": title, "status": GoalDraft}); err != nil {
		return "", err
	}
	return id, nil
}

const goalCols = `id, title, status, reason, plan, repo_root, repo_remote, created_at, updated_at`

type rowScanner interface{ Scan(dest ...any) error }

func scanGoal(r rowScanner) (Goal, error) {
	var g Goal
	var p, created, updated string
	if err := r.Scan(&g.ID, &g.Title, &g.Status, &g.Reason, &p, &g.Root, &g.Remote, &created, &updated); err != nil {
		return Goal{}, err
	}
	g.Plan = json.RawMessage(p)
	var err error
	if g.CreatedAt, err = parseTime(created); err != nil {
		return Goal{}, fmt.Errorf("goal %s: bad created_at %q: %w", g.ID, created, err)
	}
	if g.UpdatedAt, err = parseTime(updated); err != nil {
		return Goal{}, fmt.Errorf("goal %s: bad updated_at %q: %w", g.ID, updated, err)
	}
	return g, nil
}

// GetGoal loads a goal. A store scoped to a repository returns *OtherRepoError for a goal of
// another repository.
func (s *Store) GetGoal(ctx context.Context, id string) (Goal, error) {
	g, err := scanGoal(s.db.QueryRowContext(ctx, `SELECT `+goalCols+` FROM goals WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Goal{}, fmt.Errorf("goal %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Goal{}, err
	}
	if err := s.otherRepo("goal", id, g.Repo); err != nil {
		return Goal{}, err
	}
	return g, nil
}

// ListGoals returns all goals, oldest first; a store scoped to a repository returns only that
// repository's goals.
func (s *Store) ListGoals(ctx context.Context) ([]Goal, error) {
	q := `SELECT ` + goalCols + ` FROM goals`
	var args []any
	if s.repo.Root != "" {
		q += ` WHERE repo_root = ?`
		args = append(args, s.repo.Root)
	}
	rows, err := s.db.QueryContext(ctx, q+` ORDER BY rowid`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Goal
	for rows.Next() {
		g, err := scanGoal(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

// SetGoalStatus changes a goal's status and reason and records a goal-status event.
func (s *Store) SetGoalStatus(ctx context.Context, id, status, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := s.goalStatusTx(ctx, tx, id); err != nil {
		return err
	}
	if err := s.setGoalStatusTx(ctx, tx, id, status, reason); err != nil {
		return err
	}
	return tx.Commit()
}

// goalStatusTx reads goal id's status inside tx. It returns ErrNotFound for an unknown id and,
// in a store scoped to a repository, *OtherRepoError for a goal of another repository.
func (s *Store) goalStatusTx(ctx context.Context, tx *sql.Tx, id string) (string, error) {
	var status string
	var repo Repo
	err := tx.QueryRowContext(ctx, `SELECT status, repo_root, repo_remote FROM goals WHERE id = ?`, id).
		Scan(&status, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("goal %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return "", err
	}
	if err := s.otherRepo("goal", id, repo); err != nil {
		return "", err
	}
	return status, nil
}

// setGoalStatusTx changes a goal's status and reason inside tx and records a goal-status event.
func (s *Store) setGoalStatusTx(ctx context.Context, tx *sql.Tx, id, status, reason string) error {
	res, err := tx.ExecContext(ctx, `UPDATE goals SET status = ?, reason = ?, updated_at = ? WHERE id = ?`,
		status, reason, s.ts(), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("goal %s: %w", id, ErrNotFound)
	}
	return s.appendEventTx(ctx, tx, "goal-status", id, "",
		map[string]string{"status": status, "reason": reason})
}

// UpdateGoalPlan replaces a draft goal's plan and records goal-plan-updated.
func (s *Store) UpdateGoalPlan(ctx context.Context, id string, p json.RawMessage) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	status, err := s.goalStatusTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if status != GoalDraft {
		return fmt.Errorf("goal %s is %s: the plan is already approved and can no longer be changed", id, status)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE goals SET plan = ?, updated_at = ? WHERE id = ?`,
		planOrEmpty(p), s.ts(), id); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "goal-plan-updated", id, "", nil); err != nil {
		return err
	}
	return tx.Commit()
}

// ApproveGoal stores p as the draft goal's plan, creates its tasks and dependencies and sets
// the goal approved, all in one transaction.
func (s *Store) ApproveGoal(ctx context.Context, id string, p plan.Plan) error {
	raw, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("marshal plan: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	status, err := s.goalStatusTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if status != GoalDraft {
		return fmt.Errorf("goal %s is %s, not draft: only a draft goal can be approved", id, status)
	}
	now := s.ts()
	if _, err := tx.ExecContext(ctx, `UPDATE goals SET plan = ?, status = ?, reason = '', updated_at = ? WHERE id = ?`,
		string(raw), GoalApproved, now, id); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "goal-status", id, "",
		map[string]string{"status": GoalApproved, "reason": ""}); err != nil {
		return err
	}
	for _, t := range p.Tasks {
		if err := s.insertGoalTaskTx(ctx, tx, id, t, now); err != nil {
			return err
		}
	}
	// Dependencies after all tasks exist, so plan order does not matter for foreign keys.
	for _, t := range p.Tasks {
		if err := insertDepsTx(ctx, tx, id, t); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("approve goal %s: %w", id, err)
	}
	return nil
}

// insertGoalTaskTx inserts a pending task of goalID from t and records task-created.
func (s *Store) insertGoalTaskTx(ctx context.Context, tx *sql.Tx, goalID string, t taskspec.Spec, now string) error {
	full := TaskID(goalID, t.ID)
	cols, specArgs, err := specColumns(t)
	if err != nil {
		return fmt.Errorf("create task %s: %w", full, err)
	}
	args := append(append([]any{full, goalID}, specArgs...), TaskPending, now, now, goalID)
	if _, err := tx.ExecContext(ctx, `INSERT INTO tasks
		(id, goal_id, `+strings.Join(cols, ", ")+`, status, repo_root, repo_remote, created_at, updated_at)
		SELECT ?, ?, `+placeholders(len(cols))+`, ?, g.repo_root, g.repo_remote, ?, ?
		FROM goals g WHERE g.id = ?`, args...); err != nil {
		return fmt.Errorf("create task %s: %w", full, err)
	}
	return s.appendEventTx(ctx, tx, "task-created", goalID, full, map[string]string{"title": t.Title, "status": TaskPending})
}

// insertDepsTx inserts the deps rows of goal task t.
func insertDepsTx(ctx context.Context, tx *sql.Tx, goalID string, t taskspec.Spec) error {
	for _, d := range t.DependsOn {
		if _, err := tx.ExecContext(ctx, `INSERT INTO deps (task_id, depends_on) VALUES (?, ?)`,
			TaskID(goalID, t.ID), TaskID(goalID, d)); err != nil {
			return fmt.Errorf("add dependency %s -> %s: %w", t.ID, d, err)
		}
	}
	return nil
}

// AddedTask is the result of AddGoalTask.
type AddedTask struct {
	Task      Task
	DependsOn []string // full ids
	// Warnings are plan warnings about the new task; they never stop the add.
	Warnings []string
}

// AddGoalTask adds spec as a new pending task of an approved, running, done or blocked goal, in
// one transaction: it validates the goal's task graph (GoalGraph) extended by spec, inserts
// the task, its dependencies and events and puts a done goal back to approved. The goal's
// stored plan is neither read nor changed. checkCmd is the
// project's check command and tc its toolchain rules, both used only for warnings.
func (s *Store) AddGoalTask(ctx context.Context, goalID string, spec taskspec.Spec, checkCmd string, tc plan.Toolchain) (AddedTask, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return AddedTask{}, err
	}
	defer tx.Rollback()

	var status string
	err = tx.QueryRowContext(ctx, `SELECT status FROM goals WHERE id = ?`, goalID).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) {
		return AddedTask{}, fmt.Errorf("goal %s: %w", goalID, ErrNotFound)
	}
	if err != nil {
		return AddedTask{}, err
	}
	switch status {
	case GoalApproved, GoalRunning, GoalDone, GoalBlocked:
	case GoalDraft:
		return AddedTask{}, fmt.Errorf("goal %s is a draft: edit the draft with `mill plan edit %s` instead of adding a task", goalID, goalID)
	case GoalLanded:
		return AddedTask{}, fmt.Errorf("goal %s has landed: plan a new goal for more work", goalID)
	default:
		return AddedTask{}, fmt.Errorf("goal %s has status %q: tasks can only be added to an approved, running, done or blocked goal", goalID, status)
	}

	p, err := goalGraphTx(ctx, tx, goalID)
	if err != nil {
		return AddedTask{}, err
	}
	// The graph from the rows has no goal text; the approved plan had one, so Validate must
	// not report it missing.
	p.Goal = goalID
	spec.ApplyDefaults()
	p.Tasks = append(p.Tasks, spec)
	if err := p.Validate(plan.Options{MaxTasks: max(len(p.Tasks), plan.DefaultMaxTasks)}); err != nil {
		return AddedTask{}, fmt.Errorf("cannot add task %q to goal %s:\n%w", spec.ID, goalID, err)
	}
	full := TaskID(goalID, spec.ID)
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE id = ?`, full).Scan(&n); err != nil {
		return AddedTask{}, err
	}
	if n > 0 {
		return AddedTask{}, fmt.Errorf("task %q: id is already used by task %s of goal %s, ids must be unique", spec.ID, full, goalID)
	}

	statuses := map[string]string{} // local id -> status of the goal's task rows
	rows, err := tx.QueryContext(ctx, `SELECT id, status FROM tasks WHERE goal_id = ?`, goalID)
	if err != nil {
		return AddedTask{}, err
	}
	for rows.Next() {
		var id, st string
		if err := rows.Scan(&id, &st); err != nil {
			rows.Close()
			return AddedTask{}, err
		}
		_, local := SplitTaskID(id)
		statuses[local] = st
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return AddedTask{}, err
	}
	rows.Close()

	var deps []string
	for _, d := range spec.DependsOn {
		st, ok := statuses[d]
		if !ok {
			return AddedTask{}, fmt.Errorf("task %q: depends_on %q is in the plan of %s but has no task row: %w", spec.ID, d, goalID, ErrNotFound)
		}
		if st == TaskDropped {
			return AddedTask{}, fmt.Errorf("task %q: depends_on %q, which is dropped and will never run: remove %q from depends_on", spec.ID, d, d)
		}
		deps = append(deps, TaskID(goalID, d))
	}

	now := s.ts()
	if err := s.insertGoalTaskTx(ctx, tx, goalID, spec, now); err != nil {
		return AddedTask{}, err
	}
	if err := insertDepsTx(ctx, tx, goalID, spec); err != nil {
		return AddedTask{}, err
	}
	if err := s.appendEventTx(ctx, tx, "task-added", goalID, full, map[string]string{"title": spec.Title, "status": TaskPending}); err != nil {
		return AddedTask{}, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE goals SET updated_at = ? WHERE id = ?`, now, goalID); err != nil {
		return AddedTask{}, fmt.Errorf("update goal %s: %w", goalID, err)
	}
	if status == GoalDone {
		if _, err := tx.ExecContext(ctx, `UPDATE goals SET status = ?, reason = '', updated_at = ? WHERE id = ?`,
			GoalApproved, now, goalID); err != nil {
			return AddedTask{}, fmt.Errorf("set goal %s approved: %w", goalID, err)
		}
		if err := s.appendEventTx(ctx, tx, "goal-status", goalID, "",
			map[string]string{"status": GoalApproved, "reason": ""}); err != nil {
			return AddedTask{}, err
		}
	}

	settled := func(local string) bool {
		st, ok := statuses[local]
		return ok && (Done(st) || st == TaskDropped)
	}
	var warnings []string
	for _, w := range p.WarningValuesFor(checkCmd, tc) {
		if !slices.Contains(w.Tasks, spec.ID) {
			continue
		}
		if w.Kind == plan.OwnsOverlap && slices.ContainsFunc(w.Tasks, settled) {
			continue
		}
		warnings = append(warnings, w.Text)
	}

	if err := tx.Commit(); err != nil {
		return AddedTask{}, fmt.Errorf("add task %s: %w", full, err)
	}
	t, err := s.GetTask(ctx, full)
	if err != nil {
		return AddedTask{}, err
	}
	return AddedTask{Task: t, DependsOn: deps, Warnings: warnings}, nil
}

// GoalTasks returns a goal's tasks in plan (insertion) order.
func (s *Store) GoalTasks(ctx context.Context, goalID string) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM tasks WHERE goal_id = ? ORDER BY rowid`, goalID)
	if err != nil {
		return nil, err
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	var out []Task
	for _, id := range ids {
		t, err := s.GetTask(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, nil
}

// TaskDeps returns a task's direct dependencies (full ids) in plan order.
func (s *Store) TaskDeps(ctx context.Context, taskID string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT depends_on FROM deps WHERE task_id = ? ORDER BY rowid`, taskID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var d string
		if err := rows.Scan(&d); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// GoalUsage sums what all attempts of the goal's tasks spent.
func (s *Store) GoalUsage(ctx context.Context, goalID string) (budget.Usage, error) {
	var u budget.Usage
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(a.input_tokens),0), COALESCE(SUM(a.output_tokens),0),
		COALESCE(SUM(a.cache_write_tokens),0), COALESCE(SUM(a.cache_read_tokens),0), COALESCE(SUM(a.cost_usd),0)
		FROM attempts a JOIN tasks t ON t.id = a.task_id WHERE t.goal_id = ?`, goalID).
		Scan(&u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens, &u.CostUSD)
	return u, err
}

// ResetGoalTasks puts a goal's tasks back to pending with the given reason, in one
// transaction, and records a task-status event for each. A task is reset when its status is
// one of statuses and, if onlyReason is not empty, its reason equals onlyReason. It returns
// the reset task ids in plan order. A rejected or held task (held_by set) is never reset:
// ReopenRejected releases it.
func (s *Store) ResetGoalTasks(ctx context.Context, goalID string, statuses []string, onlyReason, reason string) ([]string, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("reset tasks of goal %s: %w", goalID, err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT id, status, reason FROM tasks WHERE goal_id = ? AND held_by = '' ORDER BY rowid`, goalID)
	if err != nil {
		return nil, fmt.Errorf("reset tasks of goal %s: %w", goalID, err)
	}
	var ids []string
	for rows.Next() {
		var id, status, why string
		if err := rows.Scan(&id, &status, &why); err != nil {
			rows.Close()
			return nil, err
		}
		match := false
		for _, st := range statuses {
			if status == st {
				match = true
			}
		}
		if match && (onlyReason == "" || why == onlyReason) {
			ids = append(ids, id)
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()
	for _, id := range ids {
		if _, _, err := s.setTaskStatusTx(ctx, tx, id, TaskPending, "", reason, statusOpts{}); err != nil {
			return nil, fmt.Errorf("reset task %s: %w", id, err)
		}
		if err := s.appendEventTx(ctx, tx, "task-status", goalID, id,
			map[string]string{"status": TaskPending, "phase": "", "reason": reason}); err != nil {
			return nil, err
		}
		if err := s.clearApprovalTx(ctx, tx, goalID, id, reason); err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("reset tasks of goal %s: %w", goalID, err)
	}
	return ids, nil
}

// UpdateGoalTaskSpec replaces a goal task's spec in the task row and records
// task-spec-updated, in one transaction. The id and the dependencies of the task are not
// changed: its deps rows are kept. The goal's stored plan is neither read nor changed. A store
// scoped to a repository returns *OtherRepoError for a task of another repository and changes
// nothing.
func (s *Store) UpdateGoalTaskSpec(ctx context.Context, taskID string, spec taskspec.Spec) error {
	goalID, local := SplitTaskID(taskID)
	if goalID == "" {
		return fmt.Errorf("task %s is not a goal task: use UpdateTaskSpec", taskID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var n int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM goals WHERE id = ?`, goalID).Scan(&n); err != nil {
		return err
	}
	if n == 0 {
		return fmt.Errorf("goal %s: %w", goalID, ErrNotFound)
	}
	if err := s.taskRepoTx(ctx, tx, taskID); err != nil {
		return err
	}
	deps, err := tx.QueryContext(ctx, `SELECT depends_on FROM deps WHERE task_id = ? ORDER BY rowid`, taskID)
	if err != nil {
		return err
	}
	spec.ID = local
	spec.DependsOn = nil
	for deps.Next() {
		var d string
		if err := deps.Scan(&d); err != nil {
			deps.Close()
			return err
		}
		_, l := SplitTaskID(d)
		spec.DependsOn = append(spec.DependsOn, l)
	}
	if err := deps.Err(); err != nil {
		deps.Close()
		return err
	}
	deps.Close()
	now := s.ts()
	set, args, err := setSpecColumns(spec, now)
	if err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET `+set+` WHERE id = ?`, append(args, taskID)...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("task %s: %w", taskID, ErrNotFound)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE goals SET updated_at = ? WHERE id = ?`, now, goalID); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-spec-updated", goalID, taskID, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// GoalOpsRecorded reports whether the operator actions on a goal are recorded as
// operator-action events: false for goals created before the ops_recorded migration.
func (s *Store) GoalOpsRecorded(ctx context.Context, goalID string) (bool, error) {
	var recorded int
	err := s.db.QueryRowContext(ctx, `SELECT ops_recorded FROM goals WHERE id = ?`, goalID).Scan(&recorded)
	if errors.Is(err, sql.ErrNoRows) {
		return false, fmt.Errorf("goal %s: %w", goalID, ErrNotFound)
	}
	if err != nil {
		return false, fmt.Errorf("read ops_recorded of goal %s: %w", goalID, err)
	}
	return recorded != 0, nil
}
