package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// Kinds of commands.
const (
	CommandCIFix     = "ci-fix"     // fix the failing CI of a task's pull request
	CommandRetryHeld = "retry-held" // re-prepare a task that keeps its approval
	CommandGate      = "gate"       // run a gate; a repository command when it has no task
	CommandAgent     = "agent"      // run an agent of a task's pipeline
)

// Statuses of commands.
const (
	CommandQueued  = "queued"
	CommandRunning = "running"
	CommandDone    = "done"
	CommandSkipped = "skipped"
	CommandFailed  = "failed"
)

// AgentInterrupted is the outcome of an agent command that was started and whose holder's
// process died before it ended. It is failed and never run again.
const AgentInterrupted = "interrupted"

// Command is an item of the command queue: work asked for on a task (or, with TaskID "", on
// the repository), run later by a worker. Key names its input: at most one command of a key
// is queued or running in a repository. ClaimedAt, StartedAt and EndedAt are zero until the
// command is claimed, starts and ends; one claimed but not started has ClaimedAt set and
// StartedAt zero. Waiting says what a claimed command waits on before it starts, "" when
// nothing. Step says what a running command is doing and StepSince since when (see
// SetCommandStep), "" and zero when none. ResultRef is the path under .mill/runs of what it produced, "" when none.
type Command struct {
	ID        int64
	Kind      string
	TaskID    string
	Key       string
	Input     json.RawMessage
	Priority  int
	Reason    string
	State     string
	Holder    string
	QueuedAt  time.Time
	ClaimedAt time.Time
	StartedAt time.Time
	EndedAt   time.Time
	Outcome   string
	Waiting   string
	ResultRef string
	Step      string
	StepSince time.Time
}

// QueueSpec says what QueueCommand queues. TaskID is "" for a repository command, which
// only a gate command may be: an agent command, as a ci-fix or retry-held one, needs its task.
// Key defaults to Kind+" "+TaskID and Input to {}.
type QueueSpec struct {
	Kind     string
	TaskID   string
	Key      string
	Input    json.RawMessage
	Priority int
	Reason   string
}

const keeperWorkCols = `id, kind, task_id, key, input, priority, reason, status, holder, queued_at, claimed_at, started_at, ended_at, outcome, waiting, result_ref, step, step_since`

// commandCond returns an SQL condition that keeps the commands of the store's repository: a
// task command whose task (column prefix+"task_id") is of the repository, or a repository
// command whose repo is. Pass commandArgs() for its placeholders.
func (s *Store) commandCond(prefix string) string {
	return `(? = '' OR (` + prefix + `task_id = '' AND ` + prefix + `repo IN ('', ?)) OR (` + prefix + `task_id != '' AND ` +
		prefix + `task_id IN (SELECT id FROM tasks WHERE repo_root IN ('', ?))))`
}

// commandArgs returns the placeholder values of commandCond.
func (s *Store) commandArgs() []any {
	return []any{s.repo.Root, s.repo.Root, s.repo.Root}
}

// withCommandScope appends commandArgs to args.
func (s *Store) withCommandScope(args ...any) []any {
	return append(args, s.commandArgs()...)
}

// QueueCommand queues the command spec at at and returns its id. When a command of the same
// key is already queued or running in the repository, it adds none and returns the id of that
// command with queued false. For an agent command it calls EndDeadAgents first, so the command
// returned is never one that a dead process left running.
func (s *Store) QueueCommand(ctx context.Context, spec QueueSpec, at time.Time) (id int64, queued bool, err error) {
	kind, taskID := spec.Kind, spec.TaskID
	switch kind {
	case CommandCIFix, CommandRetryHeld, CommandGate, CommandAgent:
	default:
		return 0, false, fmt.Errorf("queue command on %s: unknown kind %q; use %q, %q, %q or %q", taskID, kind, CommandCIFix, CommandRetryHeld, CommandGate, CommandAgent)
	}
	if taskID == "" && kind != CommandGate {
		return 0, false, fmt.Errorf("queue %s command: the task id is empty; pass the task the command is for (only a %s command may be a repository command)", kind, CommandGate)
	}
	key := spec.Key
	if key == "" {
		key = kind + " " + taskID
	}
	input := spec.Input
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	if !json.Valid(input) {
		return 0, false, fmt.Errorf("queue %s command on %s: the input is not valid JSON; pass a JSON document", kind, taskID)
	}
	if kind == CommandAgent {
		if err := s.EndDeadAgents(ctx, at); err != nil {
			return 0, false, fmt.Errorf("queue %s command on %s: %w", kind, taskID, err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("queue %s command on %s: %w; check that the mill database is writable and retry", kind, taskID, err)
	}
	defer tx.Rollback()
	repo := s.repo.Root
	if taskID != "" {
		err := tx.QueryRowContext(ctx, `SELECT repo_root FROM tasks WHERE id = ?`, taskID).Scan(&repo)
		if errors.Is(err, sql.ErrNoRows) {
			return 0, false, fmt.Errorf("queue %s command on %s: no such task; pass the id of an existing task", kind, taskID)
		}
		if err != nil {
			return 0, false, fmt.Errorf("queue %s command on %s: read the task: %w; check that the mill database is readable and retry", kind, taskID, err)
		}
	}
	// The unique index commands_active keeps a second queued or running command of the key out.
	res, err := tx.ExecContext(ctx, `INSERT INTO commands (kind, task_id, repo, key, input, priority, reason, status, queued_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`,
		kind, taskID, repo, key, string(input), spec.Priority, spec.Reason, CommandQueued, at.UTC().Format(timeLayout))
	if err != nil {
		return 0, false, fmt.Errorf("queue %s command on %s: %w; check that the mill database is writable, then retry", kind, taskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, false, fmt.Errorf("queue %s command on %s: %w", kind, taskID, err)
	}
	if n == 1 {
		id, err = res.LastInsertId()
		if err != nil {
			return 0, false, fmt.Errorf("queue %s command on %s: %w", kind, taskID, err)
		}
		queued = true
	} else if err := tx.QueryRowContext(ctx, `SELECT id FROM commands
		WHERE repo = ? AND key = ? AND status IN (?, ?)`, repo, key, CommandQueued, CommandRunning).Scan(&id); err != nil {
		return 0, false, fmt.Errorf("queue %s command on %s: read the command already queued: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, false, fmt.Errorf("queue %s command on %s: %w; check that the mill database is writable and retry", kind, taskID, err)
	}
	return id, queued, nil
}

// CommandQueue returns the queued and running commands of the store's repository, its
// repository commands included, oldest first.
func (s *Store) CommandQueue(ctx context.Context) ([]Command, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM commands
		WHERE status IN (?, ?) AND `+s.commandCond("")+` ORDER BY queued_at, id`,
		s.withCommandScope(CommandQueued, CommandRunning)...)
	if err != nil {
		return nil, fmt.Errorf("list commands: %w; check that the mill database is readable and retry", err)
	}
	defer rows.Close()
	var out []Command
	for rows.Next() {
		w, err := scanCommand(rows)
		if err != nil {
			return nil, fmt.Errorf("list commands: %w", err)
		}
		out = append(out, w)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list commands: %w; check that the mill database is readable and retry", err)
	}
	return out, nil
}

// CommandByID returns the command id of the store's repository. An unknown command, or one of
// another repository, is an error wrapping ErrNotFound.
func (s *Store) CommandByID(ctx context.Context, id int64) (Command, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM commands WHERE id = ? AND `+s.commandCond(""),
		s.withCommandScope(id)...)
	if err != nil {
		return Command{}, fmt.Errorf("read command %d: %w; check that the mill database is readable and retry", id, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Command{}, fmt.Errorf("read command %d: %w; check that the mill database is readable and retry", id, err)
		}
		return Command{}, fmt.Errorf("read command %d: %w; list the queue and pass the id of a command of this repository", id, ErrNotFound)
	}
	w, err := scanCommand(rows)
	if err != nil {
		return Command{}, fmt.Errorf("read command %d: %w", id, err)
	}
	return w, nil
}

// LatestEndedCommand returns the keeper work of kind on task taskID that was queued last
// among the items that ended (done or failed); ok is false when none ended. It changes nothing.
func (s *Store) LatestEndedCommand(ctx context.Context, kind, taskID string) (w Command, ok bool, err error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM commands
		WHERE kind = ? AND task_id = ? AND status IN (?, ?) AND `+s.commandCond("")+` ORDER BY id DESC LIMIT 1`,
		s.withCommandScope(kind, taskID, CommandDone, CommandFailed)...)
	if err != nil {
		return Command{}, false, fmt.Errorf("read the ended %s keeper work of %s: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	defer rows.Close()
	if rows.Next() {
		if w, err = scanCommand(rows); err != nil {
			return Command{}, false, fmt.Errorf("read the ended %s keeper work of %s: %w", kind, taskID, err)
		}
		ok = true
	}
	if err := rows.Err(); err != nil {
		return Command{}, false, fmt.Errorf("read the ended %s keeper work of %s: %w; check that the mill database is readable and retry", kind, taskID, err)
	}
	return w, ok, nil
}

// FinishCommand records that the running command id ended at at in state (done or failed)
// with outcome and resultRef (a path under .mill/runs, "" when none), and releases the claim
// its holder holds on its task. An unknown command, one of another repository or one not
// running is an error.
func (s *Store) FinishCommand(ctx context.Context, id int64, state, outcome, resultRef string, at time.Time) error {
	if state != CommandDone && state != CommandFailed {
		return fmt.Errorf("finish command %d: state %q is not %q or %q; pass one of them", id, state, CommandDone, CommandFailed)
	}
	return s.endCommand(ctx, "finish", id, state, outcome, resultRef, at)
}

// SkipCommand records that the running command id was skipped at at for reason, kept as its
// outcome, and releases the claim its holder holds on its task. An unknown command, one of
// another repository or one not running is an error.
func (s *Store) SkipCommand(ctx context.Context, id int64, reason string, at time.Time) error {
	return s.endCommand(ctx, "skip", id, CommandSkipped, reason, "", at)
}

// SkipQueuedAgents ends the queued agent commands of task taskID other than except (0 for
// none) as skipped at at, with reason as their outcome, and returns how many it ended. Running
// commands are left alone.
func (s *Store) SkipQueuedAgents(ctx context.Context, taskID string, except int64, reason string, at time.Time) (int, error) {
	if taskID == "" {
		return 0, errors.New("skip queued agent commands: the task id is empty; pass the task whose agent commands to skip")
	}
	res, err := s.db.ExecContext(ctx, `UPDATE commands SET status = ?, outcome = ?, ended_at = ?
		WHERE kind = ? AND task_id = ? AND status = ? AND id != ? AND `+s.commandCond(""),
		s.withCommandScope(CommandSkipped, reason, at.UTC().Format(timeLayout), CommandAgent, taskID, CommandQueued, except)...)
	if err != nil {
		return 0, fmt.Errorf("skip queued agent commands of %s: %w; check that the mill database is writable and retry", taskID, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("skip queued agent commands of %s: %w; check that the mill database is readable and retry", taskID, err)
	}
	return int(n), nil
}

// endCommand ends the running command id in state; verb names the action in errors.
func (s *Store) endCommand(ctx context.Context, verb string, id int64, state, outcome, resultRef string, at time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s command %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	defer tx.Rollback()
	var cur, kind, taskID, holder string
	err = tx.QueryRowContext(ctx, `SELECT status, kind, task_id, holder FROM commands WHERE id = ? AND `+s.commandCond(""),
		s.withCommandScope(id)...).Scan(&cur, &kind, &taskID, &holder)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s command %d: no such command in this repository; list the queue and pass the id of a running command", verb, id)
	}
	if err != nil {
		return fmt.Errorf("%s command %d: %w; check that the mill database is readable and retry", verb, id, err)
	}
	if cur != CommandRunning {
		return fmt.Errorf("%s command %d (%s on %s): it is %s, not running; only a running command can be ended", verb, id, kind, taskID, cur)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status = ?, outcome = ?, result_ref = ?, ended_at = ?, step = '', step_since = NULL WHERE id = ?`,
		state, outcome, resultRef, at.UTC().Format(timeLayout), id); err != nil {
		return fmt.Errorf("%s command %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	// Only a command that took its task's claim releases it: a gate or agent command took none, and
	// its holder may hold that claim for another running command of the task (the CI fixer whose
	// pipeline queued it), which would otherwise lose it and be queued again as dead.
	if holder != "" && takesTaskClaim(kind, taskID) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, taskID, holder); err != nil {
			return fmt.Errorf("%s command %d: release the claim on %s: %w; check that the mill database is writable and retry", verb, id, taskID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s command %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	return nil
}

// RequeueCommand gives the running keeper work id back to the queue unstarted: it is queued
// again with no owner, claim or start time, no waiting note and no step, and the claim its owner holds on its task is released, so
// the next claim takes it up. An unknown item, one of another repository or one not running is
// an error.
func (s *Store) RequeueCommand(ctx context.Context, id int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	defer tx.Rollback()
	var cur, kind, taskID, owner string
	err = tx.QueryRowContext(ctx, `SELECT status, kind, task_id, holder FROM commands WHERE id = ? AND `+s.commandCond(""),
		s.withCommandScope(id)...).Scan(&cur, &kind, &taskID, &owner)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("requeue keeper work %d: no such keeper work in this repository; list the queue and pass the id of a running item", id)
	}
	if err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is readable and retry", id, err)
	}
	if cur != CommandRunning {
		return fmt.Errorf("requeue keeper work %d (%s on %s): it is %s, not running; only a running item can be requeued", id, kind, taskID, cur)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status = ?, holder = '', claimed_at = NULL, started_at = NULL, waiting = '', step = '', step_since = NULL WHERE id = ?`,
		CommandQueued, id); err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	if owner != "" && takesTaskClaim(kind, taskID) {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, taskID, owner); err != nil {
			return fmt.Errorf("requeue keeper work %d: release the claim on %s: %w; check that the mill database is writable and retry", id, taskID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("requeue keeper work %d: %w; check that the mill database is writable and retry", id, err)
	}
	return nil
}

// StartCommand records that the keeper work id, running for owner, started its work at at,
// and clears what it waited on. An unknown item, one of another repository, or one not running
// for owner is an error.
func (s *Store) StartCommand(ctx context.Context, id int64, owner string, at time.Time) error {
	return s.updateOwnedCommand(ctx, "start", id, owner, `started_at = ?, waiting = ''`, at.UTC().Format(timeLayout))
}

// SetCommandWaiting records note as what the keeper work id, running for owner but not yet
// started, waits on ("" when nothing). An unknown item, one of another repository, or one not
// running for owner is an error.
func (s *Store) SetCommandWaiting(ctx context.Context, id int64, owner, note string) error {
	return s.updateOwnedCommand(ctx, "set the waiting note of", id, owner, `waiting = ?`, note)
}

// updateOwnedCommand sets set (with its arguments args) on the keeper work id when it is
// running for owner; verb names the action in errors.
func (s *Store) updateOwnedCommand(ctx context.Context, verb string, id int64, owner, set string, args ...any) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	defer tx.Rollback()
	var cur, kind, taskID, curOwner string
	err = tx.QueryRowContext(ctx, `SELECT status, kind, task_id, holder FROM commands WHERE id = ? AND `+s.commandCond(""),
		s.withCommandScope(id)...).Scan(&cur, &kind, &taskID, &curOwner)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%s keeper work %d: no such keeper work in this repository; list the queue and pass the id of a running item", verb, id)
	}
	if err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is readable and retry", verb, id, err)
	}
	if cur != CommandRunning || curOwner != owner {
		return fmt.Errorf("%s keeper work %d (%s on %s): it is %s for owner %q, not running for %q; claim the item before acting on it", verb, id, kind, taskID, cur, curOwner, owner)
	}
	// set is a constant of the callers above; only args are values.
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET `+set+` WHERE id = ?`, append(args, id)...); err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("%s keeper work %d: %w; check that the mill database is writable and retry", verb, id, err)
	}
	return nil
}

// scanCommand reads a row of keeperWorkCols.
func scanCommand(rows *sql.Rows) (Command, error) {
	var w Command
	var queuedAt, input string
	var claimedAt, startedAt, endedAt, stepSince sql.NullString
	if err := rows.Scan(&w.ID, &w.Kind, &w.TaskID, &w.Key, &input, &w.Priority, &w.Reason, &w.State, &w.Holder, &queuedAt,
		&claimedAt, &startedAt, &endedAt, &w.Outcome, &w.Waiting, &w.ResultRef,
		&w.Step, &stepSince); err != nil {
		return Command{}, err
	}
	w.Input = json.RawMessage(input)
	var err error
	if w.QueuedAt, err = rowTime("commands", w.ID, "queued_at", queuedAt); err != nil {
		return Command{}, err
	}
	if claimedAt.Valid && claimedAt.String != "" {
		if w.ClaimedAt, err = rowTime("commands", w.ID, "claimed_at", claimedAt.String); err != nil {
			return Command{}, err
		}
	}
	if startedAt.Valid && startedAt.String != "" {
		if w.StartedAt, err = rowTime("commands", w.ID, "started_at", startedAt.String); err != nil {
			return Command{}, err
		}
	}
	if endedAt.Valid && endedAt.String != "" {
		if w.EndedAt, err = rowTime("commands", w.ID, "ended_at", endedAt.String); err != nil {
			return Command{}, err
		}
	}
	if stepSince.Valid && stepSince.String != "" {
		if w.StepSince, err = rowTime("commands", w.ID, "step_since", stepSince.String); err != nil {
			return Command{}, err
		}
	}
	return w, nil
}
