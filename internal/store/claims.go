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
	Owner      string // unique per claimer: pid, a nonce of the process and one of the claimer
	PID        int
	Command    string // mill subcommand the process runs, e.g. "run": what liveness is checked against
	Executable string // argv[0] of the claiming process, to tell a reused pid apart
	// Role is only a label for what the caller is, e.g. "keep" inside `mill run`. It is
	// not stored with the claim and never used to judge liveness.
	Role string
}

// processOwner starts the Owner of every claimer this process makes: its pid and a nonce drawn
// once per process, so that a claim left by an earlier process with the same pid differs.
var processOwner = fmt.Sprintf("%d-%s-", os.Getpid(), claimNonce())

// claimNonce returns a random nonce for a claim owner.
func claimNonce() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		// crypto/rand does not fail on supported platforms; fall back to the clock.
		copy(b[:], strconv.FormatInt(time.Now().UnixNano(), 16))
	}
	return hex.EncodeToString(b[:])
}

// NewClaimer returns a Claimer labelled role for this process, as NewClaimerFor(role,
// os.Args).
func NewClaimer(role string) Claimer {
	return NewClaimerFor(role, os.Args)
}

// NewClaimerFor returns a Claimer labelled role for this process started with args. Its
// Command, which liveness is checked against, is the mill subcommand args name; it falls
// back to role only when args name none. Executable is args[0].
func NewClaimerFor(role string, args []string) Claimer {
	exe := ""
	if len(args) > 0 {
		exe = args[0]
	}
	command := millSubcommand(args)
	if command == "" {
		command = role
	}
	return Claimer{
		Owner:      processOwner + claimNonce(),
		PID:        os.Getpid(),
		Command:    command,
		Executable: exe,
		Role:       role,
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
	// MovePhase is the step of the move of the task the holder is in ("" when none, see
	// SetMovePhase); MoveLogDir is the directory of the gate logs of that move. Only the
	// reads of all claims, such as ClaimedTasks, fill them.
	MovePhase  string `json:"-"`
	MoveLogDir string `json:"-"`
}

// BusyError is returned by ClaimTasks when a task is already being worked on.
type BusyError struct {
	TaskID string
	Doing  string // e.g. "attempt 2 (implementer) running", "running (gate)", "claimed by mill run (pid 42): keep: combined check"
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
//
// Like tryGateSlot, it judges liveness (the batched ps) before the write transaction and
// never while holding SQLite's write lock: it reads the tasks and their claims, judges the
// claims held by other owners in one pass, and only then opens the immediate transaction.
// Inside it, it re-checks each task, deletes the claims judged dead by task id and owner
// (owner carries a random nonce, so a claim taken after the read never matches), and
// treats any other owner's claim that appeared since the read as live.
func (s *Store) ClaimTasks(ctx context.Context, c Claimer, ids []string) error {
	if c.Owner == "" {
		return errors.New("claim tasks: claimer has no owner; build it with NewClaimer")
	}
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
		busy, doing, err := s.claimTaskState(ctx, s.db, id)
		if err != nil {
			return err
		}
		if busy != nil {
			checks[i].err = busy
			continue
		}
		if doing != "" {
			checks[i].running = true
			checks[i].doing = doing
		}
		held, err := scanClaim(s.db.QueryRowContext(ctx, `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since
			FROM task_claims WHERE task_id = ?`, id))
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("claim task %s: %w", id, err)
		case checks[i].running || held.Owner != c.Owner:
			checks[i].held = true
			checks[i].claimAt = len(others)
			others = append(others, held)
		}
	}
	alive, err := s.claimsAlive(others)
	if err != nil {
		return fmt.Errorf("claim tasks %s: %w", strings.Join(ids, ", "), err)
	}
	dead := map[string]string{} // task id -> owner of the claim judged dead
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
		if ch.held {
			held := others[ch.claimAt]
			if alive[ch.claimAt] {
				return &BusyError{TaskID: id, Doing: claimedBy(held)}
			}
			dead[id] = held.Owner
		}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("claim tasks: %w", err)
	}
	defer tx.Rollback()
	now := s.ts()
	for _, id := range ids {
		// The task may have started running, or been claimed, since the read.
		busy, doing, err := s.claimTaskState(ctx, tx, id)
		if err != nil {
			return err
		}
		if busy != nil {
			return busy
		}
		if doing != "" {
			// Not running at the read, running now: whoever started it is alive.
			return &BusyError{TaskID: id, Doing: doing}
		}
		if owner, ok := dead[id]; ok {
			if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, id, owner); err != nil {
				return fmt.Errorf("delete dead claim on %s: %w", id, err)
			}
		}
		held, err := scanClaim(tx.QueryRowContext(ctx, `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since
			FROM task_claims WHERE task_id = ?`, id))
		switch {
		case errors.Is(err, sql.ErrNoRows):
		case err != nil:
			return fmt.Errorf("claim task %s: %w", id, err)
		case held.Owner != c.Owner:
			// Claimed by another owner after the read: its process has just claimed, so
			// it is alive.
			return &BusyError{TaskID: id, Doing: claimedBy(held)}
		}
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

// claimedBy describes a claim held by another live owner for its BusyError: "claimed by
// mill run (pid 42)", followed by ": <activity>" when the holder has set one.
func claimedBy(c TaskClaim) string {
	doing := fmt.Sprintf("claimed by mill %s (pid %d)", c.Command, c.PID)
	if c.Activity != "" {
		doing += ": " + c.Activity
	}
	return doing
}

type rowQueryer interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
}

// claimTaskState reads what task id is doing through q. busy is set when the task is
// missing (wrapping ErrNotFound) or has a running attempt. Otherwise doing describes a
// running task ("running (phase)"), or is "" when the task is not running. busy is an
// *OtherRepoError for a task of another repository than the store's. err is a failed query.
func (s *Store) claimTaskState(ctx context.Context, q rowQueryer, id string) (busy error, doing string, err error) {
	var status, phase string
	var repo Repo
	err = q.QueryRowContext(ctx, `SELECT status, phase, repo_root, repo_remote FROM tasks WHERE id = ?`, id).
		Scan(&status, &phase, &repo.Root, &repo.Remote)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("claim task %s: %w", id, ErrNotFound), "", nil
	}
	if err != nil {
		return nil, "", fmt.Errorf("claim task %s: %w", id, err)
	}
	if err := s.otherRepo("task", id, repo); err != nil {
		return err, "", nil
	}
	var n int
	var role string
	err = q.QueryRowContext(ctx, `SELECT n, role FROM attempts WHERE task_id = ? AND status = ?
		ORDER BY id DESC LIMIT 1`, id, AttemptRunning).Scan(&n, &role)
	switch {
	case err == nil:
		return &BusyError{TaskID: id, Doing: fmt.Sprintf("attempt %d (%s) running", n, role)}, "", nil
	case !errors.Is(err, sql.ErrNoRows):
		return nil, "", fmt.Errorf("claim task %s: %w", id, err)
	}
	if status == TaskRunning {
		doing = "running"
		if phase != "" {
			doing += " (" + phase + ")"
		}
	}
	return nil, doing, nil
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

// SetMovePhase records phase as the step of the move of task id, with logDir as the directory
// of its gate logs; an empty phase clears both. It addresses the claim by task id, whoever
// holds it: the caller holds it, possibly through another Claimer value. A task without a
// claim (a landed task loses its claim) records nothing.
func (s *Store) SetMovePhase(ctx context.Context, id, phase, logDir string) error {
	if phase == "" {
		logDir = ""
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE task_claims SET move_phase = ?, move_log_dir = ?
		WHERE task_id = ?`, phase, logDir, id); err != nil {
		return fmt.Errorf("set move phase of claim on %s: %w", id, err)
	}
	return nil
}

// AdvanceMovePhase is SetMovePhase for a claim that already has a move phase; it changes
// nothing when none is set.
func (s *Store) AdvanceMovePhase(ctx context.Context, id, phase, logDir string) error {
	if phase == "" {
		logDir = ""
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE task_claims SET move_phase = ?, move_log_dir = ?
		WHERE task_id = ? AND move_phase != ''`, phase, logDir, id); err != nil {
		return fmt.Errorf("advance move phase of claim on %s: %w", id, err)
	}
	return nil
}

// ClaimedTasks lists the claims whose process is still alive, by task id; a store scoped to a
// repository lists only the claims on its tasks.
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
	rows, err := q.QueryContext(ctx, `SELECT task_id, owner, pid, command, executable, claimed_at, activity, activity_since,
		move_phase, move_log_dir
		FROM task_claims WHERE `+s.repoTaskCond("task_id")+` ORDER BY task_id`, s.repoArgs()...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []TaskClaim
	for rows.Next() {
		var phase, logDir string
		c, err := scanClaim(rows, &phase, &logDir)
		if err != nil {
			return nil, err
		}
		c.MovePhase, c.MoveLogDir = phase, logDir
		out = append(out, c)
	}
	return out, rows.Err()
}

// liveClaimSplit reads every claim and judges its process: it returns the claims whose
// process is alive and those whose process has died. It runs outside any transaction, so
// the liveness check (ps) never runs while the write lock is held; pass the dead ones to
// deleteDeadClaimsTx.
func (s *Store) liveClaimSplit(ctx context.Context) (live, dead []TaskClaim, err error) {
	claims, err := s.allClaims(ctx, s.db)
	if err != nil {
		return nil, nil, fmt.Errorf("list task claims: %w", err)
	}
	alive, err := s.claimsAlive(claims)
	if err != nil {
		return nil, nil, err
	}
	for i, c := range claims {
		if alive[i] {
			live = append(live, c)
		} else {
			dead = append(dead, c)
		}
	}
	return live, dead, nil
}

// RecoverableAttempts lists the running attempts crash recovery may abandon: those whose
// task holds no live claim. Attempts of a task another live mill process has claimed (say
// `mill keep` fixing it) belong to that process and are left out. Liveness is judged
// outside any transaction.
func (s *Store) RecoverableAttempts(ctx context.Context) ([]Attempt, error) {
	live, _, err := s.liveClaimSplit(ctx)
	if err != nil {
		return nil, fmt.Errorf("list recoverable attempts: %w", err)
	}
	running, err := s.RunningAttempts(ctx)
	if err != nil {
		return nil, fmt.Errorf("list recoverable attempts: %w", err)
	}
	held := map[string]bool{}
	for _, c := range live {
		held[c.TaskID] = true
	}
	var out []Attempt
	for _, a := range running {
		if !held[a.TaskID] {
			out = append(out, a)
		}
	}
	return out, nil
}

// deleteDeadClaimsTx removes the claims in dead, judged dead by liveClaimSplit before tx
// began. Each is deleted by task id and owner, so a claim taken since the read (always by
// a new owner, whose nonce differs) is left alone.
func (s *Store) deleteDeadClaimsTx(ctx context.Context, tx *sql.Tx, dead []TaskClaim) error {
	for _, c := range dead {
		if _, err := tx.ExecContext(ctx, `DELETE FROM task_claims WHERE task_id = ? AND owner = ?`, c.TaskID, c.Owner); err != nil {
			return fmt.Errorf("delete dead claim on %s: %w", c.TaskID, err)
		}
	}
	return nil
}

// liveClaimHeldTx returns the ids of the tasks whose claim inside tx is not one of dead,
// judged dead by liveClaimSplit before tx began. A claim taken since that read (always by
// a new owner) counts as live, as ClaimTasks treats it.
func (s *Store) liveClaimHeldTx(ctx context.Context, tx *sql.Tx, dead []TaskClaim) (map[string]bool, error) {
	claims, err := s.allClaims(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("list task claims: %w", err)
	}
	gone := map[string]bool{}
	for _, c := range dead {
		gone[c.TaskID+"\x00"+c.Owner] = true
	}
	held := map[string]bool{}
	for _, c := range claims {
		if !gone[c.TaskID+"\x00"+c.Owner] {
			held[c.TaskID] = true
		}
	}
	return held, nil
}

// scanClaim reads a claim from r; extra receives the columns selected after activity_since.
func scanClaim(r rowScanner, extra ...any) (TaskClaim, error) {
	var c TaskClaim
	var at string
	var since sql.NullString
	dest := []any{&c.TaskID, &c.Owner, &c.PID, &c.Command, &c.Executable, &at, &c.Activity, &since}
	if err := r.Scan(append(dest, extra...)...); err != nil {
		return TaskClaim{}, err
	}
	var err error
	if c.ClaimedAt, err = rowTime("task_claims", c.TaskID, "claimed_at", at); err != nil {
		return TaskClaim{}, err
	}
	if since.String != "" {
		if c.ActivitySince, err = rowTime("task_claims", c.TaskID, "activity_since", since.String); err != nil {
			return TaskClaim{}, err
		}
	}
	return c, nil
}

// claimsAlive reports, for each claim in cs, whether its process is still alive and runs
// the claiming mill command. A pid reused by an unrelated process counts as dead. With an
// injected ClaimAlive it asks that per claim. Otherwise a claim made by any claimer of this
// process (processOwner) is alive, whatever its command line says: this process runs. For
// the other claims it runs kill -0 per pid to skip gone pids, then one batched command
// lookup (ps) for the pids that remain, whatever the number of claims.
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
	for i, c := range cs {
		if strings.HasPrefix(c.Owner, processOwner) {
			alive[i] = true
			continue
		}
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
		if alive[i] {
			continue // of this process
		}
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
// command: the first non-flag argument after the executable, as millSubcommand reads it.
func runsClaimer(cmdline, exe, command string) bool {
	if exe != "" && cmdline != exe && !strings.HasPrefix(cmdline, exe+" ") {
		return false
	}
	if command == "" {
		return true
	}
	fields := strings.Fields(cmdline)
	sub := millSubcommand(fields)
	want := strings.Fields(command)
	if len(want) == 0 || sub != want[0] {
		return false
	}
	// A claimed command of several words ("task run") must continue right after the
	// subcommand; the subcommand is the first occurrence of sub after the executable.
	for i := 1; i < len(fields); i++ {
		if fields[i] == sub {
			rest := fields[i:]
			return len(rest) >= len(want) && strings.Join(rest[:len(want)], " ") == strings.Join(want, " ")
		}
	}
	return false
}
