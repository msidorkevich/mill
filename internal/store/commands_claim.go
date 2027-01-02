package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// claimCommandRunning is a running command read before the transaction of ClaimCommand,
// with the claim its holder holds on the command's task (Owner "" when it holds none), or, for
// a command that takes no task claim, the holder's process to judge. started is its stored
// start, "" when it was only claimed.
type claimCommandRunning struct {
	id                  int64
	kind, owner, taskID string
	started             string
	claim               TaskClaim
}

// ClaimFilter says which commands a claim may take: only those of Kinds and, when IDs is
// not nil, only those listed in IDs too. An executor passes the kinds of the slot classes that
// have room. An agent command is taken only when Kinds names CommandAgent. IDs does not change
// the order commands are taken in.
type ClaimFilter struct {
	Kinds []string
	IDs   []int64
}

// CommandKinds lists every kind of command.
var CommandKinds = []string{CommandCIFix, CommandRetryHeld, CommandGate, CommandAgent}

// ClaimAll is the filter that lets a claim take a command of any kind but CommandAgent,
// which a filter must name.
func ClaimAll() ClaimFilter {
	return ClaimFilter{Kinds: slices.DeleteFunc(slices.Clone(CommandKinds), func(k string) bool { return k == CommandAgent })}
}

// takesTaskClaim reports whether a command of kind on taskID claims its task while it runs:
// gate, agent and repository commands do not; their holder is only the claimer's owner. The
// pipeline that queued an agent command works under the task's claim.
func takesTaskClaim(kind, taskID string) bool {
	return kind != CommandGate && kind != CommandAgent && taskID != ""
}

// holderClaim returns what the liveness of holder, the owner of a claimer, is judged by when
// no task claim records its process: the pid an owner made by NewClaimer starts with. An owner
// without one gets pid 0, which counts as dead.
func holderClaim(taskID, holder string) TaskClaim {
	pid := 0
	if head, _, ok := strings.Cut(holder, "-"); ok {
		if n, err := strconv.Atoi(head); err == nil {
			pid = n
		}
	}
	return TaskClaim{TaskID: taskID, Owner: holder, PID: pid}
}

// ClaimCommand takes the next queued command of the store's repository that f lets it take,
// marks it running with holder c.Owner from at and returns it. ok is false when nothing can
// be taken. When f is omitted, it is ClaimAll(): a command of any kind but agent may be
// taken.
//
// Commands come in this order: first those with a priority above 0 or whose task is verified
// or published (published, ci-green, ci-red or mergeable) at the claim; then by queued_at and id. A command whose task already has a
// running command is not taken, with two exceptions: a gate command waits only for a running
// gate command of its task, and an agent command only for a running agent or gate command.
//
// A ci-fix or retry-held command is taken only when its task has no live claim
// of another claimer and is not busy, and the claim claims its task for c (as ClaimTasks
// does). A gate command, an agent command and a repository
// command take no task claim.
//
// A command running under a holder whose process has died goes back to queued first, so the
// work of a crashed run is redone, except an agent command that was started: it ends as failed
// with the outcome AgentInterrupted (see EndDeadAgents). One running under a live process is left alone. The holder
// of a running claim-holding command holds the claim on its task, so its liveness is that of
// the claim; one whose holder holds no claim on its task has lost it and counts as dead. A
// gate, agent or repository command is judged by the process of its holder.
//
// Like ClaimTasks it judges liveness (ps) before the write transaction, and inside it acts
// only on what is unchanged since that read: a claim or command taken since then is held by
// a process that has just taken it, so it is alive.
func (s *Store) ClaimCommand(ctx context.Context, c Claimer, at time.Time, f ...ClaimFilter) (Command, bool, error) {
	return s.claimCommand(ctx, c, at, true, f)
}

// ClaimCommandPending takes a command as ClaimCommand does, but records only that it was
// claimed at at: its start stays unset until StartCommand, so a command that waits after its
// claim (for a gate slot, say) is told apart from one whose work runs.
func (s *Store) ClaimCommandPending(ctx context.Context, c Claimer, at time.Time, f ...ClaimFilter) (Command, bool, error) {
	return s.claimCommand(ctx, c, at, false, f)
}

// claimCommand is ClaimCommand, and ClaimCommandPending when start is false.
func (s *Store) claimCommand(ctx context.Context, c Claimer, at time.Time, start bool, filters []ClaimFilter) (Command, bool, error) {
	if c.Owner == "" {
		return Command{}, false, errors.New("claim command: the claimer has no owner; build it with NewClaimer")
	}
	if len(filters) > 1 {
		return Command{}, false, errors.New("claim command: more than one filter; pass one ClaimFilter with every kind the claim may take")
	}
	f := ClaimAll()
	if len(filters) == 1 {
		f = filters[0]
	}
	running, held, err := s.keeperWorkClaims(ctx, c)
	if err != nil {
		return Command{}, false, err
	}
	var judge []TaskClaim
	for _, r := range running {
		if r.claim.Owner != "" {
			judge = append(judge, r.claim)
		}
	}
	judge = append(judge, held...)
	alive, err := s.claimsAlive(judge)
	if err != nil {
		return Command{}, false, fmt.Errorf("claim command: %w", err)
	}
	deadClaims := map[string]string{} // task id -> owner of its claim judged dead
	var deadItems []claimCommandRunning
	i := 0
	for _, r := range running {
		if r.claim.Owner == "" {
			deadItems = append(deadItems, r)
			continue
		}
		if !alive[i] {
			deadItems = append(deadItems, r)
			if takesTaskClaim(r.kind, r.taskID) {
				deadClaims[r.taskID] = r.claim.Owner
			}
		}
		i++
	}
	for _, h := range held {
		if !alive[i] {
			deadClaims[h.TaskID] = h.Owner
		}
		i++
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Command{}, false, fmt.Errorf("claim command: %w; check that the mill database is writable and retry", err)
	}
	defer tx.Rollback()
	for _, r := range deadItems {
		if err := releaseDeadCommand(ctx, tx, r, at); err != nil {
			return Command{}, false, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT c.id, c.kind, c.task_id FROM commands c LEFT JOIN tasks t ON t.id = c.task_id
		WHERE c.status = ? AND `+s.commandCond("c.")+`
		ORDER BY CASE WHEN c.priority > 0 OR (c.task_id != '' AND t.status IN (?, ?, ?, ?, ?)) THEN 0 ELSE 1 END, c.queued_at, c.id`,
		append(s.withCommandScope(CommandQueued), TaskVerified, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable)...)
	if err != nil {
		return Command{}, false, fmt.Errorf("claim command: list the queue: %w; check that the mill database is readable and retry", err)
	}
	type queued struct {
		id           int64
		kind, taskID string
	}
	var candidates []queued
	for rows.Next() {
		var q queued
		if err := rows.Scan(&q.id, &q.kind, &q.taskID); err != nil {
			rows.Close()
			return Command{}, false, fmt.Errorf("claim command: read the queue: %w", err)
		}
		if slices.Contains(f.Kinds, q.kind) && (f.IDs == nil || slices.Contains(f.IDs, q.id)) {
			candidates = append(candidates, q)
		}
	}
	if err := rows.Close(); err != nil {
		return Command{}, false, fmt.Errorf("claim command: read the queue: %w", err)
	}
	if err := rows.Err(); err != nil {
		return Command{}, false, fmt.Errorf("claim command: read the queue: %w; check that the mill database is readable and retry", err)
	}
	for _, q := range candidates {
		if q.taskID != "" {
			// One command of a task runs at a time. A gate command waits only for a running gate
			// command of its task: the gate a task's running command (a CI fixer's pipeline run,
			// say) queued and waits for would otherwise never run. An agent command, which such a
			// command may have queued too, waits only for a running agent or gate command.
			query, args := `SELECT COUNT(*) FROM commands WHERE task_id = ? AND status = ?`, []any{q.taskID, CommandRunning}
			switch q.kind {
			case CommandGate:
				query, args = query+` AND kind = ?`, append(args, CommandGate)
			case CommandAgent:
				query, args = query+` AND kind IN (?, ?)`, append(args, CommandAgent, CommandGate)
			}
			var n int
			if err := tx.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
				return Command{}, false, fmt.Errorf("claim command %d: read the running commands of %s: %w; check that the mill database is readable and retry", q.id, q.taskID, err)
			}
			if n > 0 {
				continue
			}
		}
		claimTask := takesTaskClaim(q.kind, q.taskID)
		if claimTask {
			ok, err := s.claimableTask(ctx, tx, c, q.id, q.kind, q.taskID, deadClaims)
			if err != nil {
				return Command{}, false, err
			}
			if !ok {
				continue
			}
		}
		claimed := at.UTC().Format(timeLayout)
		var started any // NULL until StartCommand for a pending claim
		if start {
			started = claimed
		}
		if _, err := tx.ExecContext(ctx, `UPDATE commands SET status = ?, holder = ?, claimed_at = ?, started_at = ?,
			waiting = '' WHERE id = ?`, CommandRunning, c.Owner, claimed, started, q.id); err != nil {
			return Command{}, false, fmt.Errorf("claim command %d: %w; check that the mill database is writable and retry", q.id, err)
		}
		if claimTask {
			if _, err := tx.ExecContext(ctx, `INSERT INTO task_claims (task_id, owner, pid, command, executable, claimed_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (task_id) DO UPDATE SET owner = excluded.owner, pid = excluded.pid,
			command = excluded.command, executable = excluded.executable, claimed_at = excluded.claimed_at,
			activity = '', activity_since = NULL`,
				q.taskID, c.Owner, c.PID, c.Command, c.Executable, s.ts()); err != nil {
				return Command{}, false, fmt.Errorf("claim command %d: claim task %s: %w; check that the mill database is writable and retry", q.id, q.taskID, err)
			}
		}
		w, err := readCommand(ctx, tx, q.id)
		if err != nil {
			return Command{}, false, fmt.Errorf("claim command %d: %w", q.id, err)
		}
		if err := tx.Commit(); err != nil {
			return Command{}, false, fmt.Errorf("claim command %d: %w; check that the mill database is writable and retry", q.id, err)
		}
		return w, true, nil
	}
	// Nothing to take, but commands of dead processes may have been queued again or ended.
	if err := tx.Commit(); err != nil {
		return Command{}, false, fmt.Errorf("claim command: %w; check that the mill database is writable and retry", err)
	}
	return Command{}, false, nil
}

// EndDeadAgents settles at at the running agent commands of the store's repository whose
// holder's process has died: one that was started ends as failed with the outcome
// AgentInterrupted and is never run again; one that was only claimed goes back to queued.
// Commands of live holders, queued commands and commands of other kinds are left alone.
//
// Like ClaimCommand it judges liveness (ps) before the write transaction, and inside it
// changes only the commands that are still as they were read.
func (s *Store) EndDeadAgents(ctx context.Context, at time.Time) error {
	running, err := s.runningAgents(ctx)
	if err != nil {
		return err
	}
	judge := make([]TaskClaim, len(running))
	for i, r := range running {
		judge[i] = r.claim
	}
	alive, err := s.claimsAlive(judge)
	if err != nil {
		return fmt.Errorf("end agent commands of dead processes: %w", err)
	}
	var dead []claimCommandRunning
	for i, r := range running {
		if r.owner == "" || !alive[i] {
			dead = append(dead, r)
		}
	}
	if len(dead) == 0 {
		return nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("end agent commands of dead processes: %w; check that the mill database is writable and retry", err)
	}
	defer tx.Rollback()
	for _, r := range dead {
		if err := releaseDeadCommand(ctx, tx, r, at); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("end agent commands of dead processes: %w; check that the mill database is writable and retry", err)
	}
	return nil
}

// runningAgents reads, for EndDeadAgents, the running agent commands of the store's
// repository, each with its holder's process to judge.
func (s *Store) runningAgents(ctx context.Context) ([]claimCommandRunning, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id, kind, holder, task_id, COALESCE(started_at, '') FROM commands
		WHERE kind = ? AND status = ? AND `+s.commandCond("")+` ORDER BY id`,
		s.withCommandScope(CommandAgent, CommandRunning)...)
	if err != nil {
		return nil, fmt.Errorf("list the running agent commands: %w; check that the mill database is readable and retry", err)
	}
	defer rows.Close()
	var running []claimCommandRunning
	for rows.Next() {
		var r claimCommandRunning
		if err := rows.Scan(&r.id, &r.kind, &r.owner, &r.taskID, &r.started); err != nil {
			return nil, fmt.Errorf("read the running agent commands: %w", err)
		}
		r.claim = holderClaim(r.taskID, r.owner)
		running = append(running, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the running agent commands: %w; check that the mill database is readable and retry", err)
	}
	return running, nil
}

// releaseDeadCommand takes the running command r from its dead holder: a started agent command
// ends at at as failed with the outcome AgentInterrupted, any other goes back to queued. It
// changes only the command as it was read: one finished, taken again or, for an agent command,
// started since is left alone.
func releaseDeadCommand(ctx context.Context, tx *sql.Tx, r claimCommandRunning, at time.Time) error {
	if r.kind == CommandAgent && r.started != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE commands SET status = ?, outcome = ?, ended_at = ?, waiting = '', step = '', step_since = NULL
			WHERE id = ? AND status = ? AND holder = ? AND started_at = ?`,
			CommandFailed, AgentInterrupted, at.UTC().Format(timeLayout), r.id, CommandRunning, r.owner, r.started); err != nil {
			return fmt.Errorf("end agent command %d, left running by a dead process: %w; check that the mill database is writable and retry", r.id, err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE commands SET status = ?, holder = '', claimed_at = NULL, started_at = NULL,
		waiting = '', step = '', step_since = NULL WHERE id = ? AND status = ? AND holder = ? AND (kind != ? OR COALESCE(started_at, '') = '')`,
		CommandQueued, r.id, CommandRunning, r.owner, CommandAgent); err != nil {
		return fmt.Errorf("queue command %d again, left running by a dead process: %w; check that the mill database is writable and retry", r.id, err)
	}
	return nil
}

// claimableTask reports, inside the transaction of a claim by c, whether command id of kind
// on taskID may claim its task: the task is not busy, and the task has no live claim of another claimer. A claim judged dead
// (deadClaims) is deleted.
func (s *Store) claimableTask(ctx context.Context, tx *sql.Tx, c Claimer, id int64, kind, taskID string, deadClaims map[string]string) (bool, error) {
	busy, doing, err := s.claimTaskState(ctx, tx, taskID)
	if err != nil {
		return false, fmt.Errorf("claim command %d: %w", id, err)
	}
	if busy != nil || doing != "" {
		return false, nil // the task is worked on, or gone: not now
	}
	claim, err := scanClaim(tx.QueryRowContext(ctx, `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since
		FROM task_claims WHERE task_id = ?`, taskID))
	switch {
	case errors.Is(err, sql.ErrNoRows):
	case err != nil:
		return false, fmt.Errorf("claim command %d: read the claim on %s: %w", id, taskID, err)
	case claim.Owner == c.Owner:
	case deadClaims[taskID] == claim.Owner:
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, taskID, claim.Owner); err != nil {
			return false, fmt.Errorf("claim command %d: delete the dead claim on %s: %w", id, taskID, err)
		}
	default:
		return false, nil // held by a live claimer, or claimed since the read
	}
	return true, nil
}

// keeperWorkClaims reads, for ClaimCommand by c, the running commands of the store's
// repository, each with the claim its holder holds on its task (or, for a command that takes
// no task claim, the holder's process), and the claims of other owners than c on the tasks of
// queued commands that take a task claim.
func (s *Store) keeperWorkClaims(ctx context.Context, c Claimer) ([]claimCommandRunning, []TaskClaim, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT w.id, w.kind, w.holder, w.task_id, COALESCE(w.started_at, ''),
		COALESCE(c.task_id, ''), COALESCE(c.owner, ''), COALESCE(c.pid, 0), COALESCE(c.command, ''),
		COALESCE(c.executable, '')
		FROM commands w LEFT JOIN task_claims c ON c.task_id = w.task_id AND c.owner = w.holder
		WHERE w.status = ? AND `+s.commandCond("w.")+` ORDER BY w.id`,
		s.withCommandScope(CommandRunning)...)
	if err != nil {
		return nil, nil, fmt.Errorf("claim command: list the running commands: %w; check that the mill database is readable and retry", err)
	}
	var running []claimCommandRunning
	for rows.Next() {
		var r claimCommandRunning
		if err := rows.Scan(&r.id, &r.kind, &r.owner, &r.taskID, &r.started, &r.claim.TaskID, &r.claim.Owner, &r.claim.PID,
			&r.claim.Command, &r.claim.Executable); err != nil {
			rows.Close()
			return nil, nil, fmt.Errorf("claim command: read the running commands: %w", err)
		}
		if !takesTaskClaim(r.kind, r.taskID) {
			r.claim = holderClaim(r.taskID, r.owner)
			if r.owner == "" {
				r.claim.Owner = ""
			}
		}
		running = append(running, r)
	}
	if err := rows.Close(); err != nil {
		return nil, nil, fmt.Errorf("claim command: read the running commands: %w", err)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("claim command: read the running commands: %w; check that the mill database is readable and retry", err)
	}

	rows, err = s.db.QueryContext(ctx, `SELECT DISTINCT c.task_id, c.owner, c.pid, c.command, c.executable
		FROM task_claims c JOIN commands w ON w.task_id = c.task_id
		WHERE w.status = ? AND w.kind NOT IN (?, ?) AND c.owner != ? AND `+s.commandCond("w.")+` ORDER BY c.task_id`,
		s.withCommandScope(CommandQueued, CommandGate, CommandAgent, c.Owner)...)
	if err != nil {
		return nil, nil, fmt.Errorf("claim command: list the claims on queued commands: %w; check that the mill database is readable and retry", err)
	}
	defer rows.Close()
	var held []TaskClaim
	for rows.Next() {
		var h TaskClaim
		if err := rows.Scan(&h.TaskID, &h.Owner, &h.PID, &h.Command, &h.Executable); err != nil {
			return nil, nil, fmt.Errorf("claim command: read the claims on queued commands: %w", err)
		}
		held = append(held, h)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, fmt.Errorf("claim command: read the claims on queued commands: %w; check that the mill database is readable and retry", err)
	}
	return running, held, nil
}

// readCommand reads keeper work id through tx.
func readCommand(ctx context.Context, tx *sql.Tx, id int64) (Command, error) {
	rows, err := tx.QueryContext(ctx, `SELECT `+keeperWorkCols+` FROM commands WHERE id = ?`, id)
	if err != nil {
		return Command{}, fmt.Errorf("read keeper work %d: %w", id, err)
	}
	defer rows.Close()
	if !rows.Next() {
		if err := rows.Err(); err != nil {
			return Command{}, fmt.Errorf("read keeper work %d: %w", id, err)
		}
		return Command{}, fmt.Errorf("read keeper work %d: %w", id, ErrNotFound)
	}
	w, err := scanCommand(rows)
	if err != nil {
		return Command{}, fmt.Errorf("read keeper work %d: %w", id, err)
	}
	return w, nil
}
