package store

import (
	"container/heap"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// Task statuses (GR5). Only the harness changes them.
const (
	TaskPending   = "pending"
	TaskRunning   = "running"
	TaskVerified  = "verified"
	TaskPublished = "published" // published, with CI running or not recorded yet
	TaskCIGreen   = "ci-green"  // published; the latest final CI result for the published head is success
	TaskCIRed     = "ci-red"    // published; the latest final CI result for the published head is failure
	TaskMergeable = "mergeable" // published; CI is green and the keeper marked the PR ready for review at the published head
	TaskLanded    = "landed"
	TaskBlocked   = "blocked"
	TaskFailed    = "failed"
	TaskDropped   = "dropped" // abandoned by the operator; never runs again
)

// Done reports whether status is a finished task whose code later tasks may build on:
// verified, published (see IsPublished) or landed.
func Done(status string) bool {
	switch status {
	case TaskVerified, TaskLanded:
		return true
	}
	return IsPublished(status)
}

// IsPublished reports whether status is one of the published statuses: published, ci-green,
// ci-red or mergeable.
func IsPublished(status string) bool {
	switch status {
	case TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable:
		return true
	}
	return false
}

// SameStatus reports whether a and b are the same status, counting all published statuses
// (see IsPublished) as one.
func SameStatus(a, b string) bool {
	return a == b || IsPublished(a) && IsPublished(b)
}

// Finished reports whether status ends a task for good: landed or dropped. Dependents of a
// finished task no longer wait on its work.
func Finished(status string) bool {
	return status == TaskLanded || status == TaskDropped
}

// Task phases while running.
const (
	PhasePrepare    = "prepare"
	PhaseImplement  = "implement"
	PhaseGate       = "gate"
	PhaseGateWait   = "waiting for gate"
	PhaseBudgetWait = "budget-wait"
	PhaseLoadWait   = "waiting for load"
	PhaseVerify     = "verify"
	PhaseMergeCheck = "merge-check"
)

// ErrNotFound is returned when a row does not exist.
var ErrNotFound = errors.New("not found")

// Task is a stored task.
type Task struct {
	taskspec.Spec
	GoalID string `json:"goal_id,omitempty"`
	// Repo is the repository the task belongs to (JSON repo_root and repo_remote).
	Repo
	Status    string    `json:"status"`
	Phase     string    `json:"phase,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
	// Approved is true while the operator's approval of the task's current code stands.
	Approved        bool   `json:"approved,omitempty"`
	ApprovedAt      string `json:"approved_at,omitempty"`
	ApprovedAttempt int    `json:"approved_attempt,omitempty"`
	// RestackBlockedFrom is set while a blocked task is blocked because a restack of its
	// branch conflicted: the status (verified or published) it had before, which a successful
	// retry of the restack restores. Any later status change clears it.
	RestackBlockedFrom string `json:"restack_blocked_from,omitempty"`
	// HeldBy is the rejected task that holds this one: its own id when it was rejected, the
	// rejected ancestor's id when it is on hold, '' otherwise.
	HeldBy string `json:"held_by,omitempty"`
	// ReturnStatus is the status (verified or published) a held task goes back to when its
	// hold is released; '' means pending.
	ReturnStatus string `json:"return_status,omitempty"`
	// SentBack is true while the task is pending because `mill review changes` sent it back;
	// any later status change clears it.
	SentBack bool `json:"-"`
	// PublishBlocked is the approved attempt of a task blocked because publishing it failed
	// (see BlockPublish), 0 when none; any other status change clears it.
	PublishBlocked int `json:"publish_blocked,omitempty"`
	// PublishBlockCause is why publishing failed, recorded with PublishBlocked (see
	// BlockPublishCause, PublishBlockBaseMoved), '' when none; any other status change clears it.
	PublishBlockCause string `json:"publish_block_cause,omitempty"`
	// WaitReason is the Text of Wait, '' when that is nil. It is output only.
	WaitReason string `json:"wait_reason,omitempty"`
	// Wait is what the task waits on (see SetWait), nil when nothing is recorded; any status
	// change clears it.
	Wait *Wait `json:"wait,omitempty"`
	// BlockClear is what clears this blocked task (see SetBlockClear), nil when nothing is
	// recorded; any status write that leaves blocked clears it.
	BlockClear *BlockClear `json:"block_clear,omitempty"`
	// RestackWait is why the task waits to be restacked (see SetRestackWait), '' when it does
	// not; a status change, a restack block and a recorded restack clear it.
	RestackWait string `json:"restack_wait,omitempty"`
	// PRURL is the PR URL of the task's branch (branches.pr_url), "" when it has no branch row
	// or no hook printed one.
	PRURL string `json:"-"`
}

func (s *Store) ts() string { return s.now().UTC().Format(timeLayout) }

// specColumns returns the task columns that hold the fields of spec, in one order, and their
// values, with the acceptance, checks and owns lists marshalled to JSON. Every write of a
// task spec (CreateTask, UpdateTaskSpec, insertGoalTaskTx, UpdateGoalTaskSpec) uses it.
func specColumns(spec taskspec.Spec) (cols []string, args []any, err error) {
	lists := make([]string, 0, 3)
	for _, l := range []struct {
		name string
		v    []string
	}{{"acceptance", spec.Acceptance}, {"checks", spec.Checks}, {"owns", spec.Owns}} {
		b, err := json.Marshal(l.v)
		if err != nil {
			return nil, nil, fmt.Errorf("marshal %s of task %s: %w", l.name, spec.ID, err)
		}
		lists = append(lists, string(b))
	}
	cols = []string{"title", "kind", "spec", "acceptance", "checks", "owns", "size", "complexity",
		"complexity_reason", "model"}
	args = []any{spec.Title, spec.Kind, spec.Spec, lists[0], lists[1], lists[2], spec.Size,
		spec.Complexity, spec.ComplexityReason, spec.Model}
	return cols, args, nil
}

// placeholders returns n comma-separated `?`.
func placeholders(n int) string {
	return strings.TrimPrefix(strings.Repeat(", ?", n), ", ")
}

// setSpecColumns returns the SET clause and values of an UPDATE that writes spec, ending
// with updated_at = now.
func setSpecColumns(spec taskspec.Spec, now string) (string, []any, error) {
	cols, args, err := specColumns(spec)
	if err != nil {
		return "", nil, err
	}
	return strings.Join(cols, " = ?, ") + " = ?, updated_at = ?", append(args, now), nil
}

// CreateTask stores a new pending task and records a task-created event.
func (s *Store) CreateTask(ctx context.Context, spec taskspec.Spec) error {
	specCols, specArgs, err := specColumns(spec)
	if err != nil {
		return fmt.Errorf("create task %s: %w", spec.ID, err)
	}
	now := s.ts()
	cols := "id, " + strings.Join(specCols, ", ") + ", status, created_at, updated_at"
	args := append(append([]any{spec.ID}, specArgs...), TaskPending, now, now)
	if s.repo.Root != "" {
		// An unscoped store leaves the repository columns at their default ''.
		cols += `, repo_root, repo_remote`
		args = append(args, s.repo.Root, s.repo.Remote)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("create task %s: %w", spec.ID, err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO tasks (`+cols+`)
		VALUES (`+placeholders(len(args))+`)`, args...); err != nil {
		return fmt.Errorf("create task %s: %w", spec.ID, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-created", "", spec.ID, map[string]string{"title": spec.Title, "status": TaskPending}); err != nil {
		return fmt.Errorf("create task %s: %w", spec.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("create task %s: %w", spec.ID, err)
	}
	return nil
}

// taskCols are the columns scanTask reads, in its order.
const taskCols = `id, goal_id, title, kind, spec, acceptance, checks, owns, size, complexity, complexity_reason,
	model, status, phase, reason, created_at, updated_at, approved_at, approved_attempt, repo_root, repo_remote,
	held_by, return_status, restack_from, sent_back, publish_blocked, publish_block_cause, clear_kind, clear_ref, clear_free,
	restack_wait, wait, COALESCE((SELECT b.pr_url FROM branches b WHERE b.task_id = tasks.id), '')`

// scanTask reads one row of taskCols into a Task. A store scoped to a repository returns
// *OtherRepoError for a task of another repository.
func (s *Store) scanTask(r rowScanner) (Task, error) {
	var t Task
	var goal, approvedAt, restackWait sql.NullString
	var approvedAttempt sql.NullInt64
	var acc, chk, own, created, updated, wait string
	var clear BlockClear
	if err := r.Scan(&t.ID, &goal, &t.Title, &t.Kind, &t.Spec.Spec, &acc, &chk, &own, &t.Size, &t.Complexity,
		&t.ComplexityReason, &t.Model, &t.Status, &t.Phase, &t.Reason, &created, &updated, &approvedAt,
		&approvedAttempt, &t.Root, &t.Remote, &t.HeldBy, &t.ReturnStatus, &t.RestackBlockedFrom, &t.SentBack, &t.PublishBlocked,
		&t.PublishBlockCause, &clear.Kind, &clear.Ref, &clear.Free, &restackWait, &wait, &t.PRURL); err != nil {
		return Task{}, err
	}
	if err := s.otherRepo("task", t.ID, t.Repo); err != nil {
		return Task{}, err
	}
	t.GoalID = goal.String
	t.RestackWait = restackWait.String
	if clear.Kind != "" {
		t.BlockClear = &clear
	}
	if t.Complexity == "" {
		// Tasks stored before complexity existed count as medium.
		t.Complexity = "medium"
	}
	t.Approved = approvedAt.Valid
	t.ApprovedAt = approvedAt.String
	t.ApprovedAttempt = int(approvedAttempt.Int64)
	for _, f := range []struct {
		raw string
		dst *[]string
	}{{acc, &t.Acceptance}, {chk, &t.Checks}, {own, &t.Owns}} {
		if err := json.Unmarshal([]byte(f.raw), f.dst); err != nil {
			return Task{}, fmt.Errorf("task %s: corrupt list: %w", t.ID, err)
		}
	}
	var err error
	if t.Wait, err = decodeWait(t.ID, wait); err != nil {
		return Task{}, err
	}
	if t.Wait != nil {
		t.WaitReason = t.Wait.Text()
	}
	if t.CreatedAt, err = rowTime("tasks", t.ID, "created_at", created); err != nil {
		return Task{}, err
	}
	if t.UpdatedAt, err = rowTime("tasks", t.ID, "updated_at", updated); err != nil {
		return Task{}, err
	}
	return t, nil
}

// GetTask loads a task. A store scoped to a repository returns *OtherRepoError for a task of
// another repository.
func (s *Store) GetTask(ctx context.Context, id string) (Task, error) {
	t, err := s.scanTask(s.db.QueryRowContext(ctx, `SELECT `+taskCols+` FROM tasks WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Task{}, fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return Task{}, err
	}
	return t, nil
}

// BlockRestack blocks a verified or published (see IsPublished) task whose restack conflicted,
// recording reason and the exact status it had (from) in restack_from, so that a later
// successful restack can restore it. The task's approval is kept.
func (s *Store) BlockRestack(ctx context.Context, id, from, reason string) error {
	return s.blockRestack(ctx, id, from, reason, nil)
}

// HoldFlaky blocks a verified or published task as BlockRestack does, because the gate
// d.Phase at its branch head d.Head was flaky. It marks that head as flaky
// (Branch.FlakySHA) and records a gate-flaky-blocked event with d.
func (s *Store) HoldFlaky(ctx context.Context, id, from, reason string, d GateFlakyBlockedData) error {
	if d.Phase == "" || d.Head == "" {
		return fmt.Errorf("hold %s for a flaky gate: the phase (%q) and head (%q) of the gate must both be set", id, d.Phase, d.Head)
	}
	return s.blockRestack(ctx, id, from, reason, func(tx *sql.Tx, goalID string) error {
		res, err := tx.ExecContext(ctx, `UPDATE branches SET flaky_sha = ?, updated_at = ? WHERE task_id = ?`, d.Head, s.ts(), id)
		if err != nil {
			return fmt.Errorf("record the flaky head of %s: %w", id, err)
		}
		if err := branchUpdated(res, id, "record the flaky head"); err != nil {
			return err
		}
		return s.appendEventTx(ctx, tx, "gate-flaky-blocked", goalID, id, d)
	})
}

// HoldAgain blocks a task whose hold for a flaky gate was being retried as HoldFlaky blocked it,
// at the head its branch has now: no gate passed there, and none ran to its end, so no
// gate-flaky-blocked event is recorded.
func (s *Store) HoldAgain(ctx context.Context, id, from, reason string) error {
	return s.blockRestack(ctx, id, from, reason, func(tx *sql.Tx, _ string) error {
		res, err := tx.ExecContext(ctx, `UPDATE branches SET flaky_sha = head_sha, updated_at = ? WHERE task_id = ?`, s.ts(), id)
		if err != nil {
			return fmt.Errorf("hold %s again at its head: %w", id, err)
		}
		return branchUpdated(res, id, "record the held head")
	})
}

// blockRestack is BlockRestack; more, when set, runs in its transaction.
func (s *Store) blockRestack(ctx context.Context, id, from, reason string, more func(tx *sql.Tx, goalID string) error) error {
	if from != TaskVerified && !IsPublished(from) {
		return fmt.Errorf("block %s after a restack: it was %s, but only a verified or published task is restacked", id, from)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("block task %s: %w", id, err)
	}
	defer tx.Rollback()
	_, g, err := s.setTaskStatusTx(ctx, tx, id, TaskBlocked, "", reason, statusOpts{restackFrom: from})
	if err != nil {
		return fmt.Errorf("block task %s: %w", id, err)
	}
	if err := clearRestackWaitTx(ctx, tx, id); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": TaskBlocked, "phase": "", "reason": reason, "restack_from": from}); err != nil {
		return err
	}
	if more != nil {
		if err := more(tx, g); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("block task %s: %w", id, err)
	}
	return nil
}

// SetRestackWait records why task id waits to be restacked (Task.RestackWait), for example
// a parent that has not moved yet. Only a task that is not landed, dropped or blocked can
// wait; any other task is refused and left unchanged. It appends no event and leaves
// updated_at alone.
func (s *Store) SetRestackWait(ctx context.Context, id, reason string) error {
	if reason == "" {
		return fmt.Errorf("record why %s waits to restack: the reason is empty; use ClearRestackWait to clear it", id)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("record why %s waits to restack: %w", id, err)
	}
	defer tx.Rollback()
	var status string
	var repo Repo
	err = tx.QueryRowContext(ctx, `SELECT status, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("record why %s waits to restack: task %s: %w", id, id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("record why %s waits to restack: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err
	}
	switch status {
	case TaskLanded, TaskDropped:
		return fmt.Errorf("record why %s waits to restack: the task is %s and is never restacked again; nothing was changed", id, status)
	case TaskBlocked:
		return fmt.Errorf("record why %s waits to restack: the task is blocked, and a blocked task waits on its block, not on a restack; clear the block first; nothing was changed", id)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET restack_wait = ? WHERE id = ?`, reason, id); err != nil {
		return fmt.Errorf("record why %s waits to restack: %w", id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("record why %s waits to restack: %w", id, err)
	}
	return nil
}

// ClearRestackWait clears why task id waits to be restacked. A task that does not wait is
// left as it is.
func (s *Store) ClearRestackWait(ctx context.Context, id string) error {
	var repo Repo
	err := s.db.QueryRowContext(ctx, `SELECT repo_root, repo_remote FROM tasks WHERE id = ?`, id).Scan(&repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("clear why %s waits to restack: task %s: %w", id, id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("clear why %s waits to restack: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE tasks SET restack_wait = NULL WHERE id = ? AND restack_wait IS NOT NULL`, id); err != nil {
		return fmt.Errorf("clear why %s waits to restack: %w", id, err)
	}
	return nil
}

// clearRestackWaitTx clears why task id waits to be restacked inside tx.
func clearRestackWaitTx(ctx context.Context, tx *sql.Tx, id string) error {
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET restack_wait = NULL WHERE id = ? AND restack_wait IS NOT NULL`, id); err != nil {
		return fmt.Errorf("clear why %s waits to restack: %w", id, err)
	}
	return nil
}

// appendRestackedEvent appends a task-restacked event with payload for task id and, in the
// same transaction, clears why the task waited to be restacked: the restack happened.
func (s *Store) appendRestackedEvent(ctx context.Context, goalID, id, payload string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("append event task-restacked: %w", err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `INSERT INTO events (at, kind, goal_id, task_id, data) VALUES (?, ?, ?, ?, ?)`,
		s.ts(), "task-restacked", nullable(goalID), nullable(id), payload)
	if err != nil {
		return 0, fmt.Errorf("append event task-restacked: %w", err)
	}
	seq, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("append event task-restacked: %w", err)
	}
	if err := clearRestackWaitTx(ctx, tx, id); err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("append event task-restacked: %w", err)
	}
	return seq, nil
}

// SetTaskStatus changes a task's status, phase and reason and records a task-status event.
// Setting a task pending clears its approval in the same transaction. Any status change
// clears the task's RestackWait.
func (s *Store) SetTaskStatus(ctx context.Context, id, status, phase, reason string) error {
	return s.setTaskStatusAndEvents(ctx, id, status, phase, reason, "", nil)
}

// SetTaskStatusWithEvent does what SetTaskStatus does and, in the same transaction, appends
// a second event of the given kind with data for the task. A reader never sees the status
// without the event: if any step fails, nothing is committed.
func (s *Store) SetTaskStatusWithEvent(ctx context.Context, id, status, phase, reason, kind string, data any) error {
	return s.setTaskStatusAndEvents(ctx, id, status, phase, reason, kind, data)
}

// setTaskStatusAndEvents implements SetTaskStatus and SetTaskStatusWithEvent. When kind is
// empty no extra event is appended.
func (s *Store) setTaskStatusAndEvents(ctx context.Context, id, status, phase, reason, kind string, data any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("set status of task %s: %w", id, err)
	}
	defer tx.Rollback()
	_, g, err := s.setTaskStatusTx(ctx, tx, id, status, phase, reason,
		statusOpts{clearApprovalOnPending: true, approvalReason: "task set pending: " + reason})
	if err != nil {
		return err
	}
	if err := clearRestackWaitTx(ctx, tx, id); err != nil {
		return err
	}
	if err := s.appendEventTx(ctx, tx, "task-status", g, id,
		map[string]string{"status": status, "phase": phase, "reason": reason}); err != nil {
		return err
	}
	if kind != "" {
		if err := s.appendEventTx(ctx, tx, kind, g, id, data); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// ApproveTask records the operator's approval of a verified task's attempt and a
// task-approved event. A task in any other status is refused and left unchanged.
func (s *Store) ApproveTask(ctx context.Context, id string, attempt int) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("approve task %s: %w", id, err)
	}
	defer tx.Rollback()
	var status, g string
	err = tx.QueryRowContext(ctx, `SELECT status, COALESCE(goal_id, '') FROM tasks WHERE id = ?`, id).Scan(&status, &g)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("approve task %s: %w", id, err)
	}
	switch {
	case status == TaskVerified:
	case IsPublished(status):
		return fmt.Errorf("task %s is %s, not verified: published tasks are never queued, merge or reject its pull request instead", id, status)
	default:
		return fmt.Errorf("task %s is %s, not verified: only a verified task can be approved", id, status)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE tasks SET approved_at = ?, approved_attempt = ? WHERE id = ?`,
		s.ts(), attempt, id); err != nil {
		return fmt.Errorf("approve task %s: %w", id, err)
	}
	if err := s.appendEventTx(ctx, tx, "task-approved", g, id, map[string]int{"attempt": attempt}); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("approve task %s: %w", id, err)
	}
	return nil
}

// ClearApproval clears a task's approval and records a task-approval-cleared event with
// reason. A task without an approval is left alone and no event is recorded.
func (s *Store) ClearApproval(ctx context.Context, id, reason string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("clear approval of %s: %w", id, err)
	}
	defer tx.Rollback()
	var g string
	err = tx.QueryRowContext(ctx, `SELECT COALESCE(goal_id, '') FROM tasks WHERE id = ?`, id).Scan(&g)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("clear approval of %s: %w", id, err)
	}
	if err := s.clearApprovalTx(ctx, tx, g, id, reason); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("clear approval of %s: %w", id, err)
	}
	return nil
}

// clearApprovalTx clears a task's approval through tx and records task-approval-cleared, only
// when the task has an approval.
func (s *Store) clearApprovalTx(ctx context.Context, tx *sql.Tx, goalID, id, reason string) error {
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET approved_at = NULL, approved_attempt = NULL
		WHERE id = ? AND approved_at IS NOT NULL`, id)
	if err != nil {
		return fmt.Errorf("clear approval of %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("clear approval of %s: %w", id, err)
	}
	if n == 0 {
		return nil
	}
	return s.appendEventTx(ctx, tx, "task-approval-cleared", goalID, id, map[string]string{"reason": reason})
}

// ApprovedTasks returns the approved tasks whose status is verified, dependencies before
// dependents (ties by created_at, then id).
func (s *Store) ApprovedTasks(ctx context.Context) ([]Task, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM tasks WHERE approved_at IS NOT NULL AND status = ?
		AND (? = '' OR repo_root IN ('', ?)) ORDER BY created_at, id`, TaskVerified, s.repo.Root, s.repo.Root)
	if err != nil {
		return nil, fmt.Errorf("list approved tasks: %w", err)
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

	// Order over all of task_deps (deps), so an approved task follows an approved ancestor
	// even when the task between them is not in the list.
	drows, err := s.db.QueryContext(ctx, `SELECT task_id, depends_on FROM deps`)
	if err != nil {
		return nil, fmt.Errorf("list approved tasks: %w", err)
	}
	parents := map[string][]string{}
	for drows.Next() {
		var c, p string
		if err := drows.Scan(&c, &p); err != nil {
			drows.Close()
			return nil, err
		}
		parents[c] = append(parents[c], p)
	}
	if err := drows.Err(); err != nil {
		drows.Close()
		return nil, err
	}
	drows.Close()

	// Kahn's algorithm over the approved tasks. rank is a task's place in created_at, id
	// order, the tie-break: of the tasks whose approved ancestors are all listed, the one
	// with the lowest rank comes next. An approved task waits for the nearest approved tasks
	// above it on every path through deps; paths through unapproved tasks count as well.
	rank := make(map[string]int, len(ids))
	for i, id := range ids {
		rank[id] = i
	}
	children := make([][]int, len(ids))
	indegree := make([]int, len(ids))
	for i, id := range ids {
		seen := map[string]bool{}
		stack := append([]string{}, parents[id]...)
		for len(stack) > 0 {
			p := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			if seen[p] || p == id {
				continue
			}
			seen[p] = true
			if r, ok := rank[p]; ok {
				children[r] = append(children[r], i)
				indegree[i]++
				continue
			}
			stack = append(stack, parents[p]...)
		}
	}
	ready := &rankHeap{}
	for i := range ids {
		if indegree[i] == 0 {
			heap.Push(ready, i)
		}
	}
	listed := make([]bool, len(ids))
	var out []Task
	for next := 0; len(out) < len(ids); {
		var pick int
		if ready.Len() > 0 {
			pick = heap.Pop(ready).(int)
		} else {
			// Only a dependency cycle (AddDeps refuses them) leaves no task ready: take the
			// first task not yet listed, so the cycle cannot block the list.
			for listed[next] {
				next++
			}
			pick = next
		}
		if listed[pick] {
			continue
		}
		listed[pick] = true
		t, err := s.GetTask(ctx, ids[pick])
		if err != nil {
			return nil, err
		}
		out = append(out, t)
		for _, c := range children[pick] {
			if indegree[c]--; indegree[c] == 0 && !listed[c] {
				heap.Push(ready, c)
			}
		}
	}
	return out, nil
}

// rankHeap is a min-heap of task ranks, the ready set of ApprovedTasks.
type rankHeap []int

func (h rankHeap) Len() int           { return len(h) }
func (h rankHeap) Less(i, j int) bool { return h[i] < h[j] }
func (h rankHeap) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *rankHeap) Push(x any)        { *h = append(*h, x.(int)) }
func (h *rankHeap) Pop() any {
	old := *h
	x := old[len(old)-1]
	*h = old[:len(old)-1]
	return x
}

// SetTaskReason changes a task's reason only; its status and phase are left as they are.
func (s *Store) SetTaskReason(ctx context.Context, id, reason string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE tasks SET reason = ?, updated_at = ? WHERE id = ?`, reason, s.ts(), id)
	if err != nil {
		return fmt.Errorf("set reason of task %s: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	return nil
}

// Attempt is one agent run for a task.
type Attempt struct {
	ID         int64        `json:"id"`
	TaskID     string       `json:"task_id"`
	N          int          `json:"n"`
	Role       string       `json:"role"`
	Status     string       `json:"status"`
	StartedAt  time.Time    `json:"started_at"`
	EndedAt    *time.Time   `json:"ended_at,omitempty"`
	Usage      budget.Usage `json:"usage"`
	OutputPath string       `json:"output_path,omitempty"`
	LogPath    string       `json:"log_path,omitempty"`
	PID        int          `json:"pid"`
	Command    string       `json:"command"`
	// CostEstimated is true when Usage.CostUSD was estimated from tokens.
	CostEstimated bool `json:"cost_estimated"`
	// Model is the model the attempt ran with and ModelReason why it was chosen.
	Model       string `json:"model,omitempty"`
	ModelReason string `json:"model_reason,omitempty"`
	// AgentDuration is how long the agent reports it worked; 0 when unknown.
	AgentDuration time.Duration `json:"-"`
	// AgentMS is AgentDuration in milliseconds for JSON output; nil when unknown.
	AgentMS *int64 `json:"agent_ms"`
	// Marker is the value SetAttemptMarker recorded for the run; '' when none was.
	Marker string `json:"-"`
	// Origin is what started the attempt: one of the Origin constants.
	Origin string `json:"origin"`
	// Runner is the name of the runner that ran the attempt (claude, codex, opencode); ''
	// when unknown (attempts recorded before the runner was).
	Runner string `json:"runner,omitempty"`
	// CPU is the CPU time the attempt used (see SetAttemptCPU); nil when unknown.
	// It is not part of the mill/task@1 JSON document.
	CPU *time.Duration `json:"-"`
}

// Duration is how long the attempt took: the agent-reported duration when known, else the
// wall time from start to end (0 while the attempt runs).
func (a Attempt) Duration() time.Duration {
	if a.AgentDuration > 0 {
		return a.AgentDuration
	}
	if a.EndedAt == nil {
		return 0
	}
	return a.EndedAt.Sub(a.StartedAt)
}

// Attempt statuses.
const (
	AttemptRunning   = "running"
	AttemptAbandoned = "abandoned"
)

// Attempt origins: what started an attempt. OriginRun is the pipeline (mill run); the
// keep- origins are the keeper's CI fix, review fix and conflict resolution; OriginResolve is
// a conflict resolution outside the keeper.
const (
	OriginRun         = "run"
	OriginKeepCIFix   = "keep-ci-fix"
	OriginKeepFix     = "keep-fix"
	OriginKeepResolve = "keep-resolve"
	OriginResolve     = "resolve"
)

// attemptOrigins lists the valid attempt origins in the order errors name them.
var attemptOrigins = []string{OriginRun, OriginKeepCIFix, OriginKeepFix, OriginKeepResolve, OriginResolve}

// StartAttempt records the start of an agent run by the pipeline (OriginRun); see
// StartAttemptOrigin.
func (s *Store) StartAttempt(ctx context.Context, taskID string, n int, role string) (int64, error) {
	return s.StartAttemptOrigin(ctx, taskID, n, role, OriginRun)
}

// StartAttemptOrigin records the start of an agent run with what started it and returns its id.
// When the task already has a row for attempt n and role whose run never finished (running,
// abandoned, rate_limited, auth, cancelled or transient), it reuses that row: the earlier run
// is recorded as an attempt-run-abandoned event, its usage stays counted in the row (as prior
// usage that later usage updates add to), and the row starts over as running. A row that
// already finished with any other status is refused.
// An implementer or fixer run gives the task new code, so it clears the task's approval in
// the same transaction; other roles (verifier, resolver) keep it.
// The origin is stored on a new row and replaces the origin of a reused one; an empty or
// unknown origin is refused.
func (s *Store) StartAttemptOrigin(ctx context.Context, taskID string, n int, role, origin string) (int64, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("start attempt %s #%d %s: %w", taskID, n, role, err)
	}
	defer tx.Rollback()
	id, err := s.startAttemptTx(ctx, tx, taskID, n, role, origin)
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("start attempt %s #%d %s: %w", taskID, n, role, err)
	}
	return id, nil
}

// startAttemptTx is StartAttemptOrigin inside tx.
func (s *Store) startAttemptTx(ctx context.Context, tx *sql.Tx, taskID string, n int, role, origin string) (int64, error) {
	if !slices.Contains(attemptOrigins, origin) {
		return 0, fmt.Errorf("start attempt %s #%d %s: unknown origin %q; use one of %s",
			taskID, n, role, origin, strings.Join(attemptOrigins, ", "))
	}
	var (
		id           int64
		status       string
		cur, prior   budget.Usage
		curEstimated bool
	)
	err := tx.QueryRowContext(ctx, `SELECT id, status FROM attempts WHERE task_id = ? AND n = ? AND role = ?`,
		taskID, n, role).Scan(&id, &status)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// OriginRun is the column default, so the insert leaves origin out for it.
		q := `INSERT INTO attempts (task_id, n, role, status, started_at) VALUES (?, ?, ?, ?, ?)`
		args := []any{taskID, n, role, AttemptRunning, s.ts()}
		if origin != OriginRun {
			q = `INSERT INTO attempts (task_id, n, role, status, started_at, origin) VALUES (?, ?, ?, ?, ?, ?)`
			args = append(args, origin)
		}
		res, err := tx.ExecContext(ctx, q, args...)
		if err != nil {
			return 0, fmt.Errorf("start attempt %s #%d %s: %w", taskID, n, role, err)
		}
		if id, err = res.LastInsertId(); err != nil {
			return 0, fmt.Errorf("start attempt %s #%d %s: %w", taskID, n, role, err)
		}
	case err != nil:
		return 0, fmt.Errorf("start attempt %s #%d %s: read existing row: %w", taskID, n, role, err)
	case !unfinishedAttemptStatus(status):
		return 0, fmt.Errorf("start attempt %s #%d %s: the row already finished with status %s; retry the task to start a new attempt",
			taskID, n, role, status)
	default:
		if err := tx.QueryRowContext(ctx, `SELECT input_tokens, output_tokens, cache_write_tokens,
			cache_read_tokens, cost_usd, cost_estimated, prior_input_tokens, prior_output_tokens,
			prior_cache_write_tokens, prior_cache_read_tokens, prior_cost_usd FROM attempts WHERE id = ?`, id).
			Scan(&cur.InputTokens, &cur.OutputTokens, &cur.CacheWriteTokens, &cur.CacheReadTokens, &cur.CostUSD,
				&curEstimated, &prior.InputTokens, &prior.OutputTokens, &prior.CacheWriteTokens,
				&prior.CacheReadTokens, &prior.CostUSD); err != nil {
			return 0, fmt.Errorf("start attempt %s #%d %s: read usage of row %d: %w", taskID, n, role, id, err)
		}
		run := budget.Usage{
			InputTokens:      cur.InputTokens - prior.InputTokens,
			OutputTokens:     cur.OutputTokens - prior.OutputTokens,
			CacheWriteTokens: cur.CacheWriteTokens - prior.CacheWriteTokens,
			CacheReadTokens:  cur.CacheReadTokens - prior.CacheReadTokens,
			CostUSD:          cur.CostUSD - prior.CostUSD,
		}
		if err := s.appendEventTx(ctx, tx, "attempt-run-abandoned", "", taskID, map[string]any{
			"attempt": n, "role": role, "status": status, "usage": run, "cost_estimated": curEstimated,
		}); err != nil {
			return 0, fmt.Errorf("start attempt %s #%d %s: %w", taskID, n, role, err)
		}
		// The row's usage columns already hold prior + the earlier run, so they become the
		// new prior; the usage columns keep that sum until the new run reports usage.
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET status = ?, started_at = ?, ended_at = NULL,
			agent_ms = NULL, cpu_ms = NULL, pid = 0, command = '', marker = '', output_path = '', log_path = '',
			prior_input_tokens = input_tokens, prior_output_tokens = output_tokens,
			prior_cache_write_tokens = cache_write_tokens, prior_cache_read_tokens = cache_read_tokens,
			prior_cost_usd = cost_usd, prior_cost_estimated = cost_estimated, origin = ?,
			reserve_usd = 0, reserve_tokens = 0 WHERE id = ?`,
			AttemptRunning, s.ts(), origin, id); err != nil {
			return 0, fmt.Errorf("start attempt %s #%d %s: reset row %d: %w", taskID, n, role, id, err)
		}
		// The earlier run's process groups do not belong to the new run.
		if _, err := tx.ExecContext(ctx, `DELETE FROM attempt_groups WHERE attempt_id = ?`, id); err != nil {
			return 0, fmt.Errorf("start attempt %s #%d %s: clear process groups of row %d: %w", taskID, n, role, id, err)
		}
	}
	if role == RoleImplementer {
		var g string
		if err := tx.QueryRowContext(ctx, `SELECT COALESCE(goal_id, '') FROM tasks WHERE id = ?`, taskID).Scan(&g); err != nil {
			return 0, fmt.Errorf("start attempt %s #%d %s: %w", taskID, n, role, err)
		}
		// A keeper fixer keeps the approval while it runs: a killed fixer's task goes back
		// with it (see RecoverInterrupted), the keeper settles it when the fixer gets the
		// task verified, and EndFixerRun clears it otherwise.
		if origin != OriginKeepFix && origin != OriginKeepCIFix {
			if err := s.clearApprovalTx(ctx, tx, g, taskID, fmt.Sprintf("%s attempt %d started", role, n)); err != nil {
				return 0, err
			}
		}
	}
	return id, nil
}

// unfinishedAttemptStatus reports whether an attempt with status never finished its work, so
// StartAttempt may reuse its row: the run is still marked running, was abandoned, or stopped
// on a rate limit, an auth failure, a cancellation or a transient API error.
func unfinishedAttemptStatus(status string) bool {
	switch status {
	case AttemptRunning, AttemptAbandoned, "rate_limited", "auth", "cancelled", "transient":
		return true
	}
	return false
}

// RoleImplementer is the attempt role that gives a task new code; it matches
// runner.RoleImplementer, which the pipeline passes to StartAttempt. Keeper fixes run as
// implementer attempts too, told apart by their origin.
const RoleImplementer = "implementer"

// usageFromPrior sets an attempt's usage columns to the usage of its earlier runs (the
// prior_ columns, zero unless StartAttempt reused the row) plus the five bound values: input,
// output, cache write and cache read tokens, and cost.
const usageFromPrior = `input_tokens = prior_input_tokens + ?, output_tokens = prior_output_tokens + ?,
	cache_write_tokens = prior_cache_write_tokens + ?, cache_read_tokens = prior_cache_read_tokens + ?,
	cost_usd = prior_cost_usd + ?`

// FinishAttempt records how an agent run ended and what it spent. costEstimated marks a cost
// estimated from tokens rather than reported by the agent. agent, when given and positive, is
// how long the agent reports it worked; otherwise the attempt's agent duration stays unknown.
func (s *Store) FinishAttempt(ctx context.Context, id int64, status string, u budget.Usage, costEstimated bool, outputPath, logPath string, agent ...time.Duration) error {
	var agentMS sql.NullInt64
	if len(agent) > 0 && agent[0] > 0 {
		agentMS = sql.NullInt64{Int64: agent[0].Milliseconds(), Valid: true}
	}
	_, err := s.db.ExecContext(ctx, `UPDATE attempts SET status = ?, ended_at = ?, cost_estimated = (? OR prior_cost_estimated),
		`+usageFromPrior+`, output_path = ?, log_path = ?, agent_ms = ? WHERE id = ?`,
		status, s.ts(), costEstimated, u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens, u.CostUSD,
		outputPath, logPath, agentMS, id)
	return err
}

// UpdateAttemptUsage records the usage so far of a running attempt. It leaves a finished
// attempt untouched: FinishAttempt holds the final numbers.
func (s *Store) UpdateAttemptUsage(ctx context.Context, id int64, u budget.Usage, costEstimated bool) error {
	_, err := s.db.ExecContext(ctx, `UPDATE attempts SET cost_estimated = (? OR prior_cost_estimated),
		`+usageFromPrior+` WHERE id = ? AND status = ?`,
		costEstimated, u.InputTokens, u.OutputTokens, u.CacheWriteTokens, u.CacheReadTokens, u.CostUSD, id, AttemptRunning)
	if err != nil {
		return fmt.Errorf("update usage of attempt %d: %w", id, err)
	}
	return nil
}

// SetAttemptRunner records the name of the runner that runs attempt id, so crash recovery
// parses its log with that runner's parser.
func (s *Store) SetAttemptRunner(ctx context.Context, id int64, name string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE attempts SET runner = ? WHERE id = ?`, name, id)
	if err != nil {
		return fmt.Errorf("record runner of attempt %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("record runner of attempt %d: %w", id, ErrNotFound)
	}
	return nil
}

// SetAttemptProcess records the worker process (and its raw output file) of a running attempt.
func (s *Store) SetAttemptProcess(ctx context.Context, id int64, pid int, command, logPath string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE attempts SET pid = ?, command = ?, log_path = ? WHERE id = ? AND status = ?`,
		pid, command, logPath, id, AttemptRunning)
	if err != nil {
		return fmt.Errorf("record process of attempt %d: %w", id, err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("record process of attempt %d: no running attempt with that id", id)
	}
	return nil
}

// SetAttemptMarker records the marker of a running attempt.
func (s *Store) SetAttemptMarker(ctx context.Context, id int64, marker string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE attempts SET marker = ? WHERE id = ? AND status = ?`,
		marker, id, AttemptRunning)
	if err != nil {
		return fmt.Errorf("record marker of attempt %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("record marker of attempt %d: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("record marker of attempt %d: no running attempt with that id", id)
	}
	return nil
}

// AddAttemptGroup records a process group sampled for an attempt, with the time since which
// it is recorded, kept to whole seconds. Adding a pgid the attempt already has is a no-op
// that keeps the first time. An unknown attempt is refused.
func (s *Store) AddAttemptGroup(ctx context.Context, attemptID int64, pgid int, since time.Time) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO attempt_groups (attempt_id, pgid, since_unix) VALUES (?, ?, ?)
		ON CONFLICT (attempt_id, pgid) DO NOTHING`, attemptID, pgid, since.Unix()); err != nil {
		return fmt.Errorf("record process group %d of attempt %d: %w", pgid, attemptID, err)
	}
	return nil
}

// AttemptGroups returns the process groups recorded for an attempt, sorted, and the earliest
// since time among them (UTC, whole seconds). An attempt with none recorded gives no pgids
// and the zero time. Crash recovery reads the groups of each of RunningAttempts through it;
// Attempt does not carry them. They stay readable after the attempt ends, until StartAttempt
// reuses its row.
func (s *Store) AttemptGroups(ctx context.Context, attemptID int64) ([]int, time.Time, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT pgid, since_unix FROM attempt_groups WHERE attempt_id = ? ORDER BY pgid`, attemptID)
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("read process groups of attempt %d: %w", attemptID, err)
	}
	defer rows.Close()
	var pgids []int
	var since time.Time
	for rows.Next() {
		var pgid int
		var unix int64
		if err := rows.Scan(&pgid, &unix); err != nil {
			return nil, time.Time{}, fmt.Errorf("read process groups of attempt %d: %w", attemptID, err)
		}
		if t := time.Unix(unix, 0).UTC(); len(pgids) == 0 || t.Before(since) {
			since = t
		}
		pgids = append(pgids, pgid)
	}
	if err := rows.Err(); err != nil {
		return nil, time.Time{}, fmt.Errorf("read process groups of attempt %d: %w", attemptID, err)
	}
	return pgids, since, nil
}

// SetAttemptModel records the model an attempt runs with and why it was chosen.
func (s *Store) SetAttemptModel(ctx context.Context, attemptID int64, model, reason string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE attempts SET model = ?, model_reason = ? WHERE id = ?`,
		model, reason, attemptID)
	if err != nil {
		return fmt.Errorf("record model of attempt %d: %w", attemptID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("record model of attempt %d: %w", attemptID, err)
	}
	if n == 0 {
		return fmt.Errorf("record model of attempt %d: attempt %d: %w", attemptID, attemptID, ErrNotFound)
	}
	return nil
}

// RunningAttempts lists attempts whose status is running; a store scoped to a repository
// lists only the attempts of its tasks.
func (s *Store) RunningAttempts(ctx context.Context) ([]Attempt, error) {
	return s.queryAttempts(ctx, `WHERE status = ? AND `+s.repoTaskCond("task_id"), s.withRepo(AttemptRunning)...)
}

// RunningStage is a running task that has no running agent attempt: it is in a stage mill
// runs itself (prepare, gate, commit, checks, rebase, ...), or between two agent runs.
type RunningStage struct {
	TaskID string    `json:"task_id"`
	Phase  string    `json:"phase"` // as `mill goal show` prints it in "running (<phase>)"
	N      int       `json:"n"`     // highest attempt number used (0 if none)
	Since  time.Time `json:"since"` // when the task entered the phase
}

// RunningStages lists tasks whose status is running and that have no running attempt; a store
// scoped to a repository lists only its tasks.
func (s *Store) RunningStages(ctx context.Context) ([]RunningStage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.phase, t.updated_at,
		COALESCE((SELECT MAX(a.n) FROM attempts a WHERE a.task_id = t.id), 0)
		FROM tasks t WHERE t.status = ?
		AND NOT EXISTS (SELECT 1 FROM attempts a WHERE a.task_id = t.id AND a.status = ?)
		AND `+s.repoCond("t.repo_root")+`
		ORDER BY t.updated_at, t.id`, s.withRepo(TaskRunning, AttemptRunning)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RunningStage
	for rows.Next() {
		var r RunningStage
		var since string
		if err := rows.Scan(&r.TaskID, &r.Phase, &since, &r.N); err != nil {
			return nil, err
		}
		if r.Since, err = rowTime("tasks", r.TaskID, "updated_at", since); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Attempts lists a task's attempts in order.
func (s *Store) Attempts(ctx context.Context, taskID string) ([]Attempt, error) {
	return s.queryAttempts(ctx, `WHERE task_id = ?`, taskID)
}

func (s *Store) queryAttempts(ctx context.Context, where string, args ...any) ([]Attempt, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, task_id, n, role, status, started_at, ended_at,
		input_tokens, output_tokens, cache_write_tokens, cache_read_tokens, cost_usd, output_path, log_path,
		pid, command, cost_estimated, model, model_reason, agent_ms, marker, origin, COALESCE(runner, ''), cpu_ms FROM attempts `+where+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Attempt
	for rows.Next() {
		var a Attempt
		var started string
		var ended sql.NullString
		var agentMS, cpuMS sql.NullInt64
		if err := rows.Scan(&a.ID, &a.TaskID, &a.N, &a.Role, &a.Status, &started, &ended,
			&a.Usage.InputTokens, &a.Usage.OutputTokens, &a.Usage.CacheWriteTokens, &a.Usage.CacheReadTokens,
			&a.Usage.CostUSD, &a.OutputPath, &a.LogPath, &a.PID, &a.Command, &a.CostEstimated,
			&a.Model, &a.ModelReason, &agentMS, &a.Marker, &a.Origin, &a.Runner, &cpuMS); err != nil {
			return nil, err
		}
		if cpuMS.Valid {
			cpu := time.Duration(cpuMS.Int64) * time.Millisecond
			a.CPU = &cpu
		}
		if agentMS.Valid {
			ms := agentMS.Int64
			a.AgentMS = &ms
			a.AgentDuration = time.Duration(ms) * time.Millisecond
		}
		if a.StartedAt, err = rowTime("attempts", a.ID, "started_at", started); err != nil {
			return nil, err
		}
		if ended.Valid {
			var t time.Time
			if ended.String != "" {
				if t, err = rowTime("attempts", a.ID, "ended_at", ended.String); err != nil {
					return nil, err
				}
			}
			a.EndedAt = &t
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// TaskUsage sums what all of a task's attempts spent.
func (s *Store) TaskUsage(ctx context.Context, taskID string) (budget.Usage, error) {
	var u budget.Usage
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(input_tokens),0), COALESCE(SUM(output_tokens),0),
		COALESCE(SUM(cache_write_tokens),0), COALESCE(SUM(cache_read_tokens),0), COALESCE(SUM(cost_usd),0)
		FROM attempts WHERE task_id = ?`, taskID).
		Scan(&u.InputTokens, &u.OutputTokens, &u.CacheWriteTokens, &u.CacheReadTokens, &u.CostUSD)
	return u, err
}

// MaxAttemptN returns the highest attempt number used by a task (0 if none).
func (s *Store) MaxAttemptN(ctx context.Context, taskID string) (int, error) {
	var n int
	err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(n), 0) FROM attempts WHERE task_id = ?`, taskID).Scan(&n)
	return n, err
}

// TaskStatuses lists every valid task status.
var TaskStatuses = []string{TaskPending, TaskRunning, TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable, TaskLanded, TaskBlocked, TaskFailed, TaskDropped}

// TaskSummary is a task with its aggregated attempts and spend.
type TaskSummary struct {
	ID       string       `json:"id"`
	Title    string       `json:"title"`
	Status   string       `json:"status"`
	Phase    string       `json:"phase"`
	Attempts int          `json:"attempts"` // highest attempt number used (0 if none)
	Usage    budget.Usage `json:"usage"`
	// WaitReason and Wait are as in Task.
	WaitReason string `json:"wait_reason,omitempty"`
	Wait       *Wait  `json:"wait,omitempty"`
}

// TaskSummaries lists tasks oldest first (created_at, then id) in one query. A non-empty
// status keeps only tasks with that status. A store scoped to a repository lists only its tasks.
func (s *Store) TaskSummaries(ctx context.Context, status string) ([]TaskSummary, error) {
	return s.taskSummaries(ctx, `(? = '' OR t.status = ?)`, status, status)
}

// PublishedSummaries lists the tasks in any published status (see IsPublished) as
// TaskSummaries lists them.
func (s *Store) PublishedSummaries(ctx context.Context) ([]TaskSummary, error) {
	return s.taskSummaries(ctx, `t.status IN (?, ?, ?, ?)`, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable)
}

// taskSummaries lists the tasks t of the store's repository that match the SQL condition cond
// with its arguments args, oldest first.
func (s *Store) taskSummaries(ctx context.Context, cond string, args ...any) ([]TaskSummary, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT t.id, t.title, t.status, t.phase, t.wait,
		COALESCE(MAX(a.n), 0), COALESCE(SUM(a.input_tokens), 0), COALESCE(SUM(a.output_tokens), 0),
		COALESCE(SUM(a.cache_write_tokens), 0), COALESCE(SUM(a.cache_read_tokens), 0), COALESCE(SUM(a.cost_usd), 0)
		FROM tasks t LEFT JOIN attempts a ON a.task_id = t.id
		WHERE `+cond+` AND `+s.repoCond("t.repo_root")+`
		GROUP BY t.id ORDER BY t.created_at, t.id`, s.withRepo(args...)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskSummary
	for rows.Next() {
		var t TaskSummary
		var wait string
		if err := rows.Scan(&t.ID, &t.Title, &t.Status, &t.Phase, &wait, &t.Attempts,
			&t.Usage.InputTokens, &t.Usage.OutputTokens, &t.Usage.CacheWriteTokens, &t.Usage.CacheReadTokens,
			&t.Usage.CostUSD); err != nil {
			return nil, err
		}
		if t.Wait, err = decodeWait(t.ID, wait); err != nil {
			return nil, err
		}
		if t.Wait != nil {
			t.WaitReason = t.Wait.Text()
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

// Branch is a task's git branch and worktree.
type Branch struct {
	TaskID       string `json:"task_id"`
	Name         string `json:"name"`
	Base         string `json:"base"`
	BaseSHA      string `json:"base_sha"`
	HeadSHA      string `json:"head_sha,omitempty"`
	StartSHA     string `json:"start_sha,omitempty"`
	Worktree     string `json:"worktree"`
	PublishedRef string `json:"published_ref,omitempty"`
	PublishedSHA string `json:"published_sha,omitempty"`
	GateSHA      string `json:"gate_sha,omitempty"`
	// PublishedOnto is the branch the review branch was last published onto ('' before onto
	// was recorded); PRURL the task's PR URL ('' when no publish or update hook printed one).
	// Only RecordTaskPublished and RecordHookRun write them; SaveBranch keeps them.
	PublishedOnto string `json:"-"`
	PRURL         string `json:"-"`
	// FlakySHA is the head whose publish, sync or keep gate was flaky, or the one a held task
	// was moved to before its gate ran again; '' when there is none or the gate passed
	// outright since. Only HoldFlaky and HoldAgain set it and SetBranchGate clears it;
	// SaveBranch keeps it.
	FlakySHA  string    `json:"-"`
	UpdatedAt time.Time `json:"updated_at"`
}

// FlakyAtHead reports whether a publish, sync or keep gate was flaky at the branch's head. A
// task blocked by a restack is held while this is so.
func (b Branch) FlakyAtHead() bool { return b.FlakySHA != "" && b.FlakySHA == b.HeadSHA }

// SaveBranch inserts or updates a task's branch row. It never erases a published commit: an
// empty PublishedRef or PublishedSHA keeps the one stored, which another process may have
// written since b was read (only UnpublishBranch clears it). Paths that change only some
// fields use the field-scoped updates of branch_update.go.
func (s *Store) SaveBranch(ctx context.Context, b Branch) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO branches
		(task_id, name, base, base_sha, start_sha, head_sha, worktree, published_ref, published_sha, gate_sha, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(task_id) DO UPDATE SET name = excluded.name, base = excluded.base,
		base_sha = excluded.base_sha, start_sha = excluded.start_sha, head_sha = excluded.head_sha, worktree = excluded.worktree,
		published_ref = CASE WHEN excluded.published_ref = '' THEN branches.published_ref ELSE excluded.published_ref END,
		published_sha = CASE WHEN excluded.published_sha = '' THEN branches.published_sha ELSE excluded.published_sha END,
		gate_sha = excluded.gate_sha,
		updated_at = excluded.updated_at`,
		b.TaskID, b.Name, b.Base, b.BaseSHA, b.StartSHA, b.HeadSHA, b.Worktree, b.PublishedRef, b.PublishedSHA, b.GateSHA, s.ts())
	return err
}

// GetBranch loads a task's branch row.
func (s *Store) GetBranch(ctx context.Context, taskID string) (Branch, error) {
	var b Branch
	var updated string
	err := s.db.QueryRowContext(ctx, `SELECT task_id, name, base, base_sha, start_sha, head_sha, worktree,
		published_ref, published_sha, gate_sha, published_onto, pr_url, flaky_sha, updated_at FROM branches WHERE task_id = ?`, taskID).
		Scan(&b.TaskID, &b.Name, &b.Base, &b.BaseSHA, &b.StartSHA, &b.HeadSHA, &b.Worktree, &b.PublishedRef,
			&b.PublishedSHA, &b.GateSHA, &b.PublishedOnto, &b.PRURL, &b.FlakySHA, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return Branch{}, fmt.Errorf("branch for %s: %w", taskID, ErrNotFound)
	}
	if err != nil {
		return Branch{}, err
	}
	if b.UpdatedAt, err = rowTime("branches", taskID, "updated_at", updated); err != nil {
		return Branch{}, err
	}
	return b, nil
}

// MarkTaskCleaned clears a task's worktree path (the branch row and its history stay) and
// records a task-cleaned event.
func (s *Store) MarkTaskCleaned(ctx context.Context, taskID string, data map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("clear worktree of %s: %w", taskID, err)
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE branches SET worktree = '', updated_at = ? WHERE task_id = ?`, s.ts(), taskID)
	if err != nil {
		return fmt.Errorf("clear worktree of %s: %w", taskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("clear worktree of %s: %w", taskID, err)
	}
	if n == 0 {
		return fmt.Errorf("branch for %s: %w", taskID, ErrNotFound)
	}
	if err := s.appendEventTx(ctx, tx, "task-cleaned", "", taskID, data); err != nil {
		return fmt.Errorf("clear worktree of %s: %w", taskID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("clear worktree of %s: %w", taskID, err)
	}
	return nil
}

// TaskEvents returns a task's events in seq order.
func (s *Store) TaskEvents(ctx context.Context, taskID string) ([]Event, error) {
	return s.queryEvents(ctx, `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
		FROM events WHERE task_id = ? ORDER BY seq`, taskID)
}

// UpdateTaskSpec replaces a task's spec fields (used when the operator edits the task file
// before a retry) and records a task-spec-updated event. A store scoped to a repository returns
// *OtherRepoError for a task of another repository and changes nothing.
func (s *Store) UpdateTaskSpec(ctx context.Context, spec taskspec.Spec) error {
	set, args, err := setSpecColumns(spec, s.ts())
	if err != nil {
		return fmt.Errorf("update spec of %s: %w", spec.ID, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("update spec of %s: %w", spec.ID, err)
	}
	defer tx.Rollback()
	if err := s.taskRepoTx(ctx, tx, spec.ID); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `UPDATE tasks SET `+set+` WHERE id = ?`, append(args, spec.ID)...)
	if err != nil {
		return fmt.Errorf("update spec of %s: %w", spec.ID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("update spec of %s: %w", spec.ID, err)
	}
	if n == 0 {
		return fmt.Errorf("task %s: %w", spec.ID, ErrNotFound)
	}
	if err := s.appendEventTx(ctx, tx, "task-spec-updated", "", spec.ID, nil); err != nil {
		return fmt.Errorf("update spec of %s: %w", spec.ID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("update spec of %s: %w", spec.ID, err)
	}
	return nil
}

// taskRepoTx checks task id inside tx: it returns ErrNotFound for an unknown id and, in a store
// scoped to a repository, *OtherRepoError for a task of another repository.
func (s *Store) taskRepoTx(ctx context.Context, tx *sql.Tx, id string) error {
	var repo Repo
	err := tx.QueryRowContext(ctx, `SELECT repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("task %s: %w", id, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("read repository of task %s: %w", id, err)
	}
	return s.otherRepo("task", id, repo)
}

// AbandonedUsage is the usage recovered for an attempt abandoned by RecoverInterrupted.
type AbandonedUsage struct {
	Usage         budget.Usage
	CostEstimated bool
}

// RecoverInterrupted repairs the state a killed run left behind: running tasks go back to
// pending (approval cleared), or, when a killed fixer recorded a return_status, back to that
// status (verified, published, ci-green, ci-red or mergeable) with their approval kept, and running attempts become abandoned, in one transaction, recording the usage
// given per attempt id (attempts not in usage keep the usage recorded while they ran), and task claims of dead
// processes are deleted. It records a task-recovered event
// per task. A running goal none of whose tasks is still running or held by a live claim goes
// back to approved, with a goal-status event. A task whose claim is held by a live process (say `mill keep` fixing it) is
// not interrupted: it and its running attempts are left alone, as RecoverableAttempts
// leaves them out. A store scoped to a repository recovers only its own tasks, attempts and
// claims; another repository's are left alone even when their holder is dead. Only call it
// while holding the run lock.
func (s *Store) RecoverInterrupted(ctx context.Context, usage map[int64]AbandonedUsage) (tasks int, attempts int, err error) {
	// Judge claim liveness (ps) before the write transaction, never while holding its lock.
	_, dead, err := s.liveClaimSplit(ctx)
	if err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}
	defer tx.Rollback()
	const reason = "recovered after an interrupted run"
	held, err := s.liveClaimHeldTx(ctx, tx, dead)
	if err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `SELECT id, return_status FROM tasks WHERE status = ? AND `+s.repoCond("repo_root")+` ORDER BY id`,
		s.withRepo(TaskRunning)...)
	if err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}
	var ids []string
	returnTo := map[string]string{}
	for rows.Next() {
		var id, ret string
		if err := rows.Scan(&id, &ret); err != nil {
			rows.Close()
			return 0, 0, err
		}
		if held[id] {
			continue
		}
		ids = append(ids, id)
		returnTo[id] = ret
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, 0, err
	}
	rows.Close()

	now := s.ts()
	for _, id := range ids {
		// A killed fixer's task goes back to the status it ran from (return_status), its
		// approval, branch and published commit kept; any other task becomes pending.
		to := TaskPending
		steps := []string{TaskPending}
		switch ret := returnTo[id]; {
		case ret == TaskVerified:
			to, steps = TaskVerified, []string{TaskVerified}
		case IsPublished(ret):
			// running goes to published through verified, as a fixer that succeeds does, and
			// from there to the CI status it had; mergeable is reached only from ci-green.
			to, steps = ret, []string{TaskVerified, TaskPublished}
			if ret == TaskMergeable {
				steps = append(steps, TaskCIGreen)
			}
			if ret != TaskPublished {
				steps = append(steps, ret)
			}
		}
		var g string
		for _, step := range steps {
			if _, g, err = s.setTaskStatusTx(ctx, tx, id, step, "", reason, statusOpts{clearReturn: returnTo[id] != ""}); err != nil {
				return 0, 0, fmt.Errorf("recover task %s: %w", id, err)
			}
		}
		payload, _ := json.Marshal(map[string]string{"status": to, "reason": reason})
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO events (at, kind, goal_id, task_id, data) VALUES (?, ?, ?, ?, ?)`,
			now, "task-recovered", nullable(g), id, string(payload)); err != nil {
			return 0, 0, fmt.Errorf("record recovery of %s: %w", id, err)
		}
		if to != TaskPending {
			continue
		}
		if err := s.clearApprovalTx(ctx, tx, g, id, reason); err != nil {
			return 0, 0, err
		}
	}
	arows, err := tx.QueryContext(ctx, `SELECT id, task_id FROM attempts WHERE status = ? AND `+s.repoTaskCond("task_id")+`
		ORDER BY id`, s.withRepo(AttemptRunning)...)
	if err != nil {
		return 0, 0, fmt.Errorf("recover attempts: %w", err)
	}
	var aids []int64
	for arows.Next() {
		var id int64
		var taskID string
		if err := arows.Scan(&id, &taskID); err != nil {
			arows.Close()
			return 0, 0, err
		}
		if held[taskID] {
			continue
		}
		aids = append(aids, id)
	}
	if err := arows.Err(); err != nil {
		arows.Close()
		return 0, 0, err
	}
	arows.Close()
	for _, id := range aids {
		u, ok := usage[id]
		if !ok {
			// No usage was recovered: the usage columns keep what UpdateAttemptUsage recorded
			// while the attempt ran.
			if _, err := tx.ExecContext(ctx, `UPDATE attempts SET status = ?, ended_at = ? WHERE id = ?`,
				AttemptAbandoned, now, id); err != nil {
				return 0, 0, fmt.Errorf("recover attempt %d: %w", id, err)
			}
			continue
		}
		// Recorded spend is never lowered: each usage column becomes the larger of what is
		// recorded and prior + recovered, and the cost keeps its recorded estimated flag
		// unless the recovered cost replaces it.
		if _, err := tx.ExecContext(ctx, `UPDATE attempts SET status = ?, ended_at = ?,
			cost_estimated = CASE WHEN prior_cost_usd + ? > cost_usd THEN (? OR prior_cost_estimated) ELSE cost_estimated END,
			input_tokens = MAX(input_tokens, prior_input_tokens + ?),
			output_tokens = MAX(output_tokens, prior_output_tokens + ?),
			cache_write_tokens = MAX(cache_write_tokens, prior_cache_write_tokens + ?),
			cache_read_tokens = MAX(cache_read_tokens, prior_cache_read_tokens + ?),
			cost_usd = MAX(cost_usd, prior_cost_usd + ?) WHERE id = ?`,
			AttemptAbandoned, now, u.Usage.CostUSD, u.CostEstimated, u.Usage.InputTokens, u.Usage.OutputTokens,
			u.Usage.CacheWriteTokens, u.Usage.CacheReadTokens, u.Usage.CostUSD, id); err != nil {
			return 0, 0, fmt.Errorf("recover attempt %d: %w", id, err)
		}
	}
	n := len(aids)
	if err := s.clearWaitsTx(ctx, tx); err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}
	if err := s.recoverRunningGoalsTx(ctx, tx, held, reason); err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}
	if err := s.deleteDeadClaimsTx(ctx, tx, dead); err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, 0, fmt.Errorf("recover interrupted run: %w", err)
	}
	return len(ids), n, nil
}

// recoverRunningGoalsTx sets every running goal back to approved, recording a goal-status
// event with reason, when none of its tasks is still running and none is held by a live
// claim (held, from liveClaimHeldTx): a killed run leaves its goals running. A store scoped
// to a repository recovers only its own goals.
func (s *Store) recoverRunningGoalsTx(ctx context.Context, tx *sql.Tx, held map[string]bool, reason string) error {
	rows, err := tx.QueryContext(ctx, `SELECT id FROM goals WHERE status = ? AND `+s.repoCond("repo_root")+` ORDER BY id`,
		s.withRepo(GoalRunning)...)
	if err != nil {
		return fmt.Errorf("list running goals: %w", err)
	}
	var goals []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("list running goals: %w", err)
		}
		goals = append(goals, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("list running goals: %w", err)
	}
	rows.Close()
	for _, g := range goals {
		busy, err := s.goalBusyTx(ctx, tx, g, held)
		if err != nil {
			return err
		}
		if busy {
			continue
		}
		if _, err := tx.ExecContext(ctx, `UPDATE goals SET status = ?, reason = ?, updated_at = ? WHERE id = ?`,
			GoalApproved, reason, s.ts(), g); err != nil {
			return fmt.Errorf("set goal %s approved: %w", g, err)
		}
		if err := s.appendEventTx(ctx, tx, "goal-status", g, "",
			map[string]string{"status": GoalApproved, "reason": reason}); err != nil {
			return fmt.Errorf("set goal %s approved: %w", g, err)
		}
	}
	return nil
}

// goalBusyTx reports whether one of goal g's tasks is running or held by a live claim.
func (s *Store) goalBusyTx(ctx context.Context, tx *sql.Tx, g string, held map[string]bool) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, status FROM tasks WHERE goal_id = ?`, g)
	if err != nil {
		return false, fmt.Errorf("list the tasks of goal %s: %w", g, err)
	}
	defer rows.Close()
	for rows.Next() {
		var id, status string
		if err := rows.Scan(&id, &status); err != nil {
			return false, fmt.Errorf("list the tasks of goal %s: %w", g, err)
		}
		if status == TaskRunning || held[id] {
			return true, nil
		}
	}
	if err := rows.Err(); err != nil {
		return false, fmt.Errorf("list the tasks of goal %s: %w", g, err)
	}
	return false, nil
}

// HoldsClaim reports whether c holds the claim on task id.
func (s *Store) HoldsClaim(ctx context.Context, c Claimer, id string) (bool, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM task_claims WHERE task_id = ? AND owner = ?`, id, c.Owner).Scan(&n); err != nil {
		return false, fmt.Errorf("read the claim on %s: %w", id, err)
	}
	return n > 0, nil
}
