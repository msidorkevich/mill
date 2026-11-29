package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Claimer is a mill command that claims tasks while it works on them. Claims are
// short-lived: the command releases them when it is done, and a claim whose process has
// died is taken over.
type Claimer struct {
	Owner      string // unique per claimer: pid and a random nonce
	PID        int
	Command    string // mill subcommand, e.g. "run"
	Executable string // argv[0] of the claiming process, to tell a reused pid apart
}

// NewClaimer returns a Claimer for this process running the mill subcommand command.
func NewClaimer(command string) Claimer {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; fall back to the clock.
		copy(b[:], strconv.FormatInt(time.Now().UnixNano(), 16))
	}
	pid := os.Getpid()
	exe := ""
	if len(os.Args) > 0 {
		exe = os.Args[0]
	}
	return Claimer{
		Owner:      fmt.Sprintf("%d-%s", pid, hex.EncodeToString(b[:])),
		PID:        pid,
		Command:    command,
		Executable: exe,
	}
}

// TaskClaim is a stored claim on a task.
type TaskClaim struct {
	TaskID     string    `json:"task_id"`
	Owner      string    `json:"owner"`
	PID        int       `json:"pid"`
	Command    string    `json:"command"`
	Executable string    `json:"executable,omitempty"`
	ClaimedAt  time.Time `json:"claimed_at"`
	// Activity is what the holder is doing with the task ("" until it says); ActivitySince
	// is when it last set Activity (zero until then).
	Activity      string    `json:"activity,omitempty"`
	ActivitySince time.Time `json:"activity_since,omitempty"`
}

// BusyError is returned by ClaimTasks when a task is already being worked on.
type BusyError struct {
	TaskID string
	Doing  string // e.g. "attempt 2 (implementer) running", "running (gate)", "claimed by mill run (pid 42)"
	// Recover is set when the task is running but no live process holds it: it was
	// interrupted, and a mill run recovers it.
	Recover bool
}

func (e *BusyError) Error() string {
	msg := fmt.Sprintf("task %s is busy: %s; retry when it finishes", e.TaskID, e.Doing)
	if e.Recover {
		msg += "; if no mill run is active, run `mill run <goal>` once to recover interrupted tasks"
	}
	return msg
}

// ClaimTasks claims every task in ids for c, or none of them. A task is busy when its
// status is running, when it has a running attempt, or when another owner's live process
// holds a claim on it; ClaimTasks then returns a *BusyError and claims nothing. A claim
// held by a dead process is replaced.
func (s *Store) ClaimTasks(ctx context.Context, c Claimer, ids []string) error {
	if c.Owner == "" {
		return errors.New("claim tasks: claimer has no owner; build it with NewClaimer")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("claim tasks: %w", err)
	}
	defer tx.Rollback()
	now := s.ts()
	// First gather what each task is doing, then judge every claim held by another owner
	// in one liveness pass, then decide in the order of ids.
	type check struct {
		err     error  // not found or busy without looking at its claim
		running bool   // status is running: busy, and recovered only if no live holder exists
		doing   string // what a running task is doing, for its BusyError
		held    bool   // a claim is judged by liveness (another owner's, or on a running task)
		claimAt int    // index of that claim in others
	}
	checks := make([]check, len(ids))
	var others []TaskClaim
	for i, id := range ids {
		var status, phase string
		err := tx.QueryRowContext(ctx, `SELECT status, phase FROM tasks WHERE id = ?`, id).Scan(&status, &phase)
		if errors.Is(err, sql.ErrNoRows) {
			checks[i].err = fmt.Errorf("claim task %s: %w", id, ErrNotFound)
			continue
		}
		if err != nil {
			return fmt.Errorf("claim task %s: %w", id, err)
		}
		var n int
		var role string
		err = tx.QueryRowContext(ctx, `SELECT n, role FROM attempts WHERE task_id = ? AND status = ?
			ORDER BY id DESC LIMIT 1`, id, AttemptRunning).Scan(&n, &role)
		switch {
		case err == nil:
			checks[i].err = &BusyError{TaskID: id, Doing: fmt.Sprintf("attempt %d (%s) running", n, role)}
			continue
		case !errors.Is(err, sql.ErrNoRows):
			return fmt.Errorf("claim task %s: %w", id, err)
		}
		if status == TaskRunning {
			checks[i].running = true
			checks[i].doing = "running"
			if phase != "" {
				checks[i].doing += " (" + phase + ")"
			}
		}
		held, err := scanClaim(tx.QueryRowContext(ctx, `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since
			FROM task_claims WHERE task_id = ?`, id))
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("claim task %s: %w", id, err)
		case status == TaskRunning || held.Owner != c.Owner:
			checks[i].held = true
			checks[i].claimAt = len(others)
			others = append(others, held)
		}
	}
	alive, err := s.claimsAlive(others)
	if err != nil {
		return fmt.Errorf("claim tasks %s: %w", strings.Join(ids, ", "), err)
	}
	for i, id := range ids {
		ch := checks[i]
		if ch.err != nil {
			return ch.err
		}
		if ch.running {
			if ch.held && alive[ch.claimAt] {
				return &BusyError{TaskID: id, Doing: ch.doing}
			}
			return &BusyError{TaskID: id, Doing: ch.doing, Recover: true}
		}
		if ch.held && alive[ch.claimAt] {
			held := others[ch.claimAt]
			return &BusyError{TaskID: id, Doing: fmt.Sprintf("claimed by mill %s (pid %d)", held.Command, held.PID)}
		}
	}
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `INSERT INTO task_claims (task_id, owner, pid, command, executable, claimed_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT (task_id) DO UPDATE SET owner = excluded.owner, pid = excluded.pid,
			command = excluded.command, executable = excluded.executable, claimed_at = excluded.claimed_at,
			activity = '', activity_since = NULL`,
			id, c.Owner, c.PID, c.Command, c.Executable, now); err != nil {
			return fmt.Errorf("claim task %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("claim tasks: %w", err)
	}
	return nil
}

// ReleaseClaims deletes c's claims on ids. Claims held by other owners are left alone.
func (s *Store) ReleaseClaims(ctx context.Context, c Claimer, ids []string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("release claims: %w", err)
	}
	defer tx.Rollback()
	for _, id := range ids {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, id, c.Owner); err != nil {
			return fmt.Errorf("release claim on %s: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("release claims: %w", err)
	}
	return nil
}

// SetClaimActivity records activity as what c is doing with task id, since now. It changes
// only a claim c holds; a claim held by another claimer, or no claim, is an error.
func (s *Store) SetClaimActivity(ctx context.Context, c Claimer, id, activity string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE task_claims SET activity = ?, activity_since = ?
		WHERE task_id = ? AND owner = ?`, activity, s.ts(), id, c.Owner)
	if err != nil {
		return fmt.Errorf("set activity of claim on %s: %w", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("set activity of claim on %s: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("set activity of claim on %s: the claim is not held by mill %s (pid %d); claim the task before setting its activity", id, c.Command, c.PID)
	}
	return nil
}

// ClaimedTasks lists the claims whose process is still alive, by task id.
func (s *Store) ClaimedTasks(ctx context.Context) (map[string]TaskClaim, error) {
	claims, err := s.allClaims(ctx, s.db)
	if err != nil {
		return nil, fmt.Errorf("list task claims: %w", err)
	}
	alive, err := s.claimsAlive(claims)
	if err != nil {
		return nil, fmt.Errorf("list task claims: %w", err)
	}
	out := map[string]TaskClaim{}
	for i, c := range claims {
		if alive[i] {
			out[c.TaskID] = c
		}
	}
	return out, nil
}

type queryer interface {
	QueryContext(ctx context.Context, q string, args ...any) (*sql.Rows, error)
}

func (s *Store) allClaims(ctx context.Context, q queryer) ([]TaskClaim, error) {
	rows, err := q.QueryContext(ctx, `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since
		FROM task_claims ORDER BY task_id`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskClaim
	for rows.Next() {
		c, err := scanClaim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// deleteDeadClaimsTx removes the claims whose process has died.
func (s *Store) deleteDeadClaimsTx(ctx context.Context, tx *sql.Tx) error {
	claims, err := s.allClaims(ctx, tx)
	if err != nil {
		return fmt.Errorf("list task claims: %w", err)
	}
	alive, err := s.claimsAlive(claims)
	if err != nil {
		return err
	}
	for i, c := range claims {
		if alive[i] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, c.TaskID, c.Owner); err != nil {
			return fmt.Errorf("delete dead claim on %s: %w", c.TaskID, err)
		}
	}
	return nil
}

func scanClaim(r rowScanner) (TaskClaim, error) {
	var c TaskClaim
	var at string
	var since sql.NullString
	if err := r.Scan(&c.TaskID, &c.Owner, &c.PID, &c.Command, &c.Executable, &at, &c.Activity, &since); err != nil {
		return TaskClaim{}, err
	}
	c.ClaimedAt, _ = parseTime(at)
	if since.Valid {
		c.ActivitySince, _ = parseTime(since.String)
	}
	return c, nil
}

// claimsAlive reports, for each claim in cs, whether its process is still alive and runs
// the claiming mill command. A pid reused by an unrelated process counts as dead. With an
// injected ClaimAlive it asks that per claim. Otherwise it runs kill -0 per pid to skip
// gone pids, then one batched command lookup (ps) for the pids that remain, whatever the
// number of claims.
func (s *Store) claimsAlive(cs []TaskClaim) ([]bool, error) {
	alive := make([]bool, len(cs))
	if s.alive != nil {
		for i, c := range cs {
			ok, err := s.alive(c)
			if err != nil {
				return nil, fmt.Errorf("check claim of pid %d on %s: %w", c.PID, c.TaskID, err)
			}
			alive[i] = ok
		}
		return alive, nil
	}
	checked := map[int]bool{}
	exists := map[int]bool{}
	var pids []int
	for _, c := range cs {
		if c.PID <= 0 || checked[c.PID] {
			continue
		}
		checked[c.PID] = true
		ok, err := pidExists(c.PID)
		if err != nil {
			return nil, fmt.Errorf("check claim of pid %d on %s: %w", c.PID, c.TaskID, err)
		}
		if ok {
			exists[c.PID] = true
			pids = append(pids, c.PID)
		}
	}
	if len(pids) == 0 {
		return alive, nil
	}
	cmds, err := s.commands(pids)
	if err != nil {
		return nil, fmt.Errorf("ps failed for pids %s: %w; check that ps works on this machine and retry", joinPIDs(pids), err)
	}
	for i, c := range cs {
		line, ok := cmds[c.PID]
		alive[i] = exists[c.PID] && ok && line != "" && runsClaimer(line, c.Executable, c.Command)
	}
	return alive, nil
}

// pidExists reports whether kill -0 finds pid. EPERM means it exists under another user.
func pidExists(pid int) (bool, error) {
	if err := syscall.Kill(pid, 0); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return false, nil
		}
		if !errors.Is(err, syscall.EPERM) {
			return false, fmt.Errorf("kill -0 %d: %w", pid, err)
		}
	}
	return true, nil
}

func joinPIDs(pids []int) string {
	ss := make([]string, len(pids))
	for i, p := range pids {
		ss[i] = strconv.Itoa(p)
	}
	return strings.Join(ss, ",")
}

// psCommands is the default ProcessCommands: one `ps -o pid=,command= -p <pids>` call,
// parsed into pid -> command line. Pids absent from the result are not running. ps exits
// 1 when some of the pids are gone; that is told apart from a real failure by stderr being
// empty and stdout parsing.
func psCommands(pids []int) (map[int]string, error) {
	cmd := exec.Command("ps", "-o", "pid=,command=", "-p", joinPIDs(pids))
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 1 || strings.TrimSpace(stderr.String()) != "" {
			return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
	}
	return parsePSCommands(string(out))
}

// parsePSCommands parses `ps -o pid=,command=` output: one process per line, a pid padded
// with leading spaces, then the command line (which may contain spaces).
func parsePSCommands(out string) (map[int]string, error) {
	cmds := map[int]string{}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pidStr, rest := line, ""
		if i := strings.IndexAny(line, " \t"); i >= 0 {
			pidStr, rest = line[:i], line[i+1:]
		}
		pid, err := strconv.Atoi(pidStr)
		if err != nil || pid <= 0 {
			return nil, fmt.Errorf("unparsable ps output line %q: want a pid then the command", line)
		}
		cmds[pid] = strings.TrimSpace(rest)
	}
	return cmds, nil
}

// runsClaimer reports whether the command line cmdline is exe running the mill subcommand
// command.
func runsClaimer(cmdline, exe, command string) bool {
	if exe != "" && cmdline != exe && !strings.HasPrefix(cmdline, exe+" ") {
		return false
	}
	if command == "" {
		return true
	}
	return strings.Contains(" "+cmdline+" ", " "+command+" ")
}
