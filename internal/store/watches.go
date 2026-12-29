package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// KeeperWatch is a stored keeper watch: a mill process keeping the goals of a repository,
// and its last pass over them.
type KeeperWatch struct {
	ID         int64
	RepoRoot   string
	GoalID     string // '' = every goal of the repository
	Owner      string
	PID        int
	Command    string
	Executable string
	StartedAt  time.Time
	// The last pass: when it started and ended (zero until then), what it did and the error
	// it ended with ('' when none). NextPassAt is when the next pass is due (zero when unknown).
	PassStartedAt time.Time
	PassEndedAt   time.Time
	Actions       []string
	PassError     string
	NextPassAt    time.Time
	StoppedAt     time.Time // zero while the watch runs
	StopReason    string
	// Step is what the watch is doing in its pass ('' when idle), WaitsOn what it waits for
	// there ('' when nothing), and StepSince when the step began (zero when no step).
	Step      string
	WaitsOn   string
	StepSince time.Time
	// PassRunning is set when a pass started after the last pass ended.
	PassRunning bool
	// Live is set when the watch is not stopped and its process still runs the watching mill
	// command, judged as claims are.
	Live bool
	// OwnerLive is set, stopped or not, when the watch's process still runs the watching mill
	// command, judged as claims are.
	OwnerLive bool
}

// claim returns w as a claim, for the claim liveness check.
func (w KeeperWatch) claim() TaskClaim {
	return TaskClaim{TaskID: "keeper watch " + strconv.FormatInt(w.ID, 10), Owner: w.Owner, PID: w.PID, Command: w.Command, Executable: w.Executable}
}

const keeperWatchCols = `id, repo_root, goal_id, owner, pid, command, executable, started_at, pass_started_at,
	pass_ended_at, pass_actions, pass_error, next_pass_at, stopped_at, stop_reason, step, waits_on, step_since`

// StartKeeperWatch records that c watches goal (or every goal when goal is "") of the
// repository at root, from at, and returns the watch id. It first deletes the watches of the
// same root and goal that are stopped or whose process has died.
func (s *Store) StartKeeperWatch(ctx context.Context, c Claimer, root, goal string, at time.Time) (int64, error) {
	if root == "" {
		return 0, errors.New("start keeper watch: the repository root is empty; pass the root of the git repository")
	}
	// Judge liveness (ps) before writing, never while holding the write lock.
	ws, err := s.queryKeeperWatches(ctx, `repo_root = ? AND goal_id = ?`, root, goal)
	if err != nil {
		return 0, fmt.Errorf("start keeper watch of %s: %w; check that the mill database is readable and retry", watchTarget(root, goal), err)
	}
	if err := s.judgeKeeperWatches(ws); err != nil {
		return 0, fmt.Errorf("start keeper watch of %s: %w", watchTarget(root, goal), err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("start keeper watch of %s: %w; check that the mill database is writable and retry", watchTarget(root, goal), err)
	}
	defer tx.Rollback()
	for _, w := range ws {
		if w.Live {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM keeper_watches WHERE id = ? AND owner = ?`, w.ID, w.Owner); err != nil {
			return 0, fmt.Errorf("delete ended keeper watch %d: %w; check that the mill database is writable and retry", w.ID, err)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO keeper_watches (repo_root, goal_id, owner, pid, command, executable, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, root, goal, c.Owner, c.PID, c.Command, c.Executable, watchTime(at))
	if err != nil {
		return 0, fmt.Errorf("start keeper watch of %s: %w; check that the mill database is writable and retry", watchTarget(root, goal), err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("start keeper watch of %s: %w", watchTarget(root, goal), err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("start keeper watch of %s: %w; check that the mill database is writable and retry", watchTarget(root, goal), err)
	}
	return id, nil
}

// KeeperPassStarted records that watch id started a pass at at.
func (s *Store) KeeperPassStarted(ctx context.Context, id int64, at time.Time) error {
	return s.updateKeeperWatch(ctx, id, "record the pass start of", `pass_started_at = ?`, watchTime(at))
}

// KeeperPassEnded records that the pass of watch id ended at at with actions and passErr
// ("" when it succeeded), and that the next pass is due at next; a zero next stores none.
func (s *Store) KeeperPassEnded(ctx context.Context, id int64, at time.Time, actions []string, passErr string, next time.Time) error {
	if actions == nil {
		actions = []string{}
	}
	b, err := json.Marshal(actions)
	if err != nil {
		return fmt.Errorf("record the pass end of keeper watch %d: encode actions: %w; retry the pass", id, err)
	}
	var nextAt any
	if !next.IsZero() {
		nextAt = watchTime(next)
	}
	return s.updateKeeperWatch(ctx, id, "record the pass end of",
		`pass_ended_at = ?, pass_actions = ?, pass_error = ?, next_pass_at = ?, step = '', waits_on = '', step_since = NULL`,
		watchTime(at), string(b), passErr, nextAt)
}

// StopKeeperWatch records that watch id stopped at at for reason.
func (s *Store) StopKeeperWatch(ctx context.Context, id int64, at time.Time, reason string) error {
	return s.updateKeeperWatch(ctx, id, "stop", `stopped_at = ?, stop_reason = ?, step = '', waits_on = '', step_since = NULL`, watchTime(at), reason)
}

// SetKeeperWatchStep records that watch id is in step since at, waiting on waitsOn (” when
// it waits on nothing).
func (s *Store) SetKeeperWatchStep(ctx context.Context, id int64, step, waitsOn string, at time.Time) error {
	return s.updateKeeperWatch(ctx, id, "record the step of", `step = ?, waits_on = ?, step_since = ?`, step, waitsOn, watchTime(at))
}

// updateKeeperWatch sets set (with args) on watch id; a missing watch is an error.
func (s *Store) updateKeeperWatch(ctx context.Context, id int64, what, set string, args ...any) error {
	res, err := s.db.ExecContext(ctx, `UPDATE keeper_watches SET `+set+` WHERE id = ?`, append(args, id)...)
	if err != nil {
		return fmt.Errorf("%s keeper watch %d: %w; check that the mill database is writable and retry", what, id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("%s keeper watch %d: %w; check that the mill database is writable and retry", what, id, err)
	}
	if n == 0 {
		return fmt.Errorf("%s keeper watch %d: no such watch (it was removed when another watch of its goal started); start a new watch", what, id)
	}
	return nil
}

// KeeperWatches lists the keeper watches, with Live judged as claims are; a store scoped to a
// repository lists only that repository's watches.
func (s *Store) KeeperWatches(ctx context.Context) ([]KeeperWatch, error) {
	ws, err := s.queryKeeperWatches(ctx, s.repoCond("repo_root"), s.repoArgs()...)
	if err != nil {
		return nil, fmt.Errorf("list keeper watches: %w; check that the mill database is readable and retry", err)
	}
	if err := s.judgeKeeperWatches(ws); err != nil {
		return nil, fmt.Errorf("list keeper watches: %w", err)
	}
	return ws, nil
}

// judgeKeeperWatches sets OwnerLive on each of ws (its process still runs the watching mill
// command, stopped or not) and Live (not stopped and OwnerLive).
func (s *Store) judgeKeeperWatches(ws []KeeperWatch) error {
	if len(ws) == 0 {
		return nil
	}
	cs := make([]TaskClaim, len(ws))
	for i, w := range ws {
		cs[i] = w.claim()
	}
	alive, err := s.claimsAlive(cs)
	if err != nil {
		return err
	}
	for i := range ws {
		ws[i].OwnerLive = alive[i]
		ws[i].Live = alive[i] && ws[i].StoppedAt.IsZero()
	}
	return nil
}

func (s *Store) queryKeeperWatches(ctx context.Context, cond string, args ...any) ([]KeeperWatch, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+keeperWatchCols+` FROM keeper_watches WHERE `+cond+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []KeeperWatch
	for rows.Next() {
		w, err := scanKeeperWatch(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, w)
	}
	return out, rows.Err()
}

func scanKeeperWatch(r rowScanner) (KeeperWatch, error) {
	var w KeeperWatch
	var started, actions string
	var passStarted, passEnded, next, stopped, stepSince sql.NullString
	if err := r.Scan(&w.ID, &w.RepoRoot, &w.GoalID, &w.Owner, &w.PID, &w.Command, &w.Executable, &started,
		&passStarted, &passEnded, &actions, &w.PassError, &next, &stopped, &w.StopReason, &w.Step, &w.WaitsOn, &stepSince); err != nil {
		return KeeperWatch{}, err
	}
	var err error
	if w.StartedAt, err = parseTime(started); err != nil {
		return KeeperWatch{}, fmt.Errorf("keeper watch %d has an unreadable start time %q: %w", w.ID, started, err)
	}
	for _, f := range []struct {
		v   sql.NullString
		dst *time.Time
	}{{passStarted, &w.PassStartedAt}, {passEnded, &w.PassEndedAt}, {next, &w.NextPassAt}, {stopped, &w.StoppedAt}, {stepSince, &w.StepSince}} {
		if !f.v.Valid {
			continue
		}
		if *f.dst, err = parseTime(f.v.String); err != nil {
			return KeeperWatch{}, fmt.Errorf("keeper watch %d has an unreadable time %q: %w", w.ID, f.v.String, err)
		}
	}
	if err := json.Unmarshal([]byte(actions), &w.Actions); err != nil {
		return KeeperWatch{}, fmt.Errorf("keeper watch %d has corrupt pass actions: %w", w.ID, err)
	}
	w.PassRunning = !w.PassStartedAt.IsZero() && w.PassStartedAt.After(w.PassEndedAt)
	return w, nil
}

// WatchForGoal returns the watch in ws that covers goal of the repository at root: one of
// that goal, or one of every goal (goal "") of root. It prefers a live watch, then the one
// whose last pass or start is latest.
func WatchForGoal(ws []KeeperWatch, root, goal string) (KeeperWatch, bool) {
	var best KeeperWatch
	found := false
	for _, w := range ws {
		if !(w.GoalID == goal && (goal != "" || w.RepoRoot == root)) && !(w.GoalID == "" && w.RepoRoot == root) {
			continue
		}
		if !found || (w.Live && !best.Live) || (w.Live == best.Live && watchLatest(w).After(watchLatest(best))) {
			best, found = w, true
		}
	}
	return best, found
}

// watchLatest returns the latest of w's start and last pass times.
func watchLatest(w KeeperWatch) time.Time {
	t := w.StartedAt
	for _, u := range []time.Time{w.PassStartedAt, w.PassEndedAt} {
		if u.After(t) {
			t = u
		}
	}
	return t
}

func watchTarget(root, goal string) string {
	if goal == "" {
		return "every goal of " + root
	}
	return "goal " + goal + " of " + root
}

// watchTime formats t as stored in keeper_watches.
func watchTime(t time.Time) string { return t.UTC().Format(timeLayout) }
