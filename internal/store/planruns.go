package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"time"
)

const planRunsMigrationSQL = `
CREATE TABLE IF NOT EXISTS plan_runs (
	id         INTEGER PRIMARY KEY,
	repo_root  TEXT NOT NULL,
	goal_text  TEXT NOT NULL DEFAULT '',
	owner      TEXT NOT NULL,              -- Claimer.Owner: pid and a random nonce
	pid        INTEGER NOT NULL,
	command    TEXT NOT NULL DEFAULT '',   -- mill subcommand, e.g. "plan"
	executable TEXT NOT NULL DEFAULT '',   -- argv[0] of the planning process
	started_at TEXT NOT NULL,
	ended_at   TEXT NULL,
	goal_id    TEXT NOT NULL DEFAULT ''    -- the goal the run created, '' when none
);
CREATE INDEX IF NOT EXISTS plan_runs_repo ON plan_runs(repo_root);
`

// PlanRun is a stored planning run: a mill process planning a goal of a repository.
type PlanRun struct {
	ID         int64
	RepoRoot   string
	GoalText   string
	Owner      string
	PID        int
	Command    string
	Executable string
	StartedAt  time.Time
	EndedAt    time.Time // zero while the run has not ended
	GoalID     string    // the goal the run created, '' when none
	// Live is set when the run has not ended and its process still runs the planning mill
	// command, judged as claims are.
	Live bool
}

// claim returns r as a claim, for the claim liveness check.
func (r PlanRun) claim() TaskClaim {
	return TaskClaim{TaskID: "plan run " + strconv.FormatInt(r.ID, 10), Owner: r.Owner, PID: r.PID, Command: r.Command, Executable: r.Executable}
}

const planRunCols = `id, repo_root, goal_text, owner, pid, command, executable, started_at, ended_at, goal_id`

// StartPlanRun records that c plans a goal described by text in the repository at root, from
// at, and returns the run id. It first deletes the runs of the same root that ended or whose
// process has died.
func (s *Store) StartPlanRun(ctx context.Context, c Claimer, root, text string, at time.Time) (int64, error) {
	if root == "" {
		return 0, errors.New("start plan run: the repository root is empty; pass the root of the git repository")
	}
	// Judge liveness (ps) before writing, never while holding the write lock.
	rs, err := s.queryPlanRuns(ctx, `repo_root = ?`, root)
	if err != nil {
		return 0, fmt.Errorf("start plan run of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if err := s.judgePlanRuns(rs); err != nil {
		return 0, fmt.Errorf("start plan run of %s: %w", root, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("start plan run of %s: %w; check that the mill database is writable and retry", root, err)
	}
	defer tx.Rollback()
	for _, r := range rs {
		if r.Live {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM plan_runs WHERE id = ? AND owner = ?`, r.ID, r.Owner); err != nil {
			return 0, fmt.Errorf("delete ended plan run %d: %w; check that the mill database is writable and retry", r.ID, err)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO plan_runs (repo_root, goal_text, owner, pid, command, executable, started_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`, root, text, c.Owner, c.PID, c.Command, c.Executable, watchTime(at))
	if err != nil {
		return 0, fmt.Errorf("start plan run of %s: %w; check that the mill database is writable and retry", root, err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("start plan run of %s: %w", root, err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("start plan run of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return id, nil
}

// EndPlanRun records that plan run id ended at at, having created goal goalID (” when it
// created none). A missing run is an error.
func (s *Store) EndPlanRun(ctx context.Context, id int64, at time.Time, goalID string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE plan_runs SET ended_at = ?, goal_id = ? WHERE id = ?`, watchTime(at), goalID, id)
	if err != nil {
		return fmt.Errorf("end plan run %d: %w; check that the mill database is writable and retry", id, err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return fmt.Errorf("end plan run %d: %w; check that the mill database is writable and retry", id, err)
	}
	if n == 0 {
		return fmt.Errorf("end plan run %d: no such plan run (it was removed when another planning run of its repository started); nothing to record", id)
	}
	return nil
}

// PlanRuns lists the planning runs that have not ended, with Live judged as claims are; a
// store scoped to a repository lists only that repository's runs.
func (s *Store) PlanRuns(ctx context.Context) ([]PlanRun, error) {
	rs, err := s.queryPlanRuns(ctx, `ended_at IS NULL AND `+s.repoCond("repo_root"), s.repoArgs()...)
	if err != nil {
		return nil, fmt.Errorf("list plan runs: %w; check that the mill database is readable and retry", err)
	}
	if err := s.judgePlanRuns(rs); err != nil {
		return nil, fmt.Errorf("list plan runs: %w", err)
	}
	return rs, nil
}

// judgePlanRuns sets Live on each of rs: not ended, and its process alive.
func (s *Store) judgePlanRuns(rs []PlanRun) error {
	var running []int
	var cs []TaskClaim
	for i, r := range rs {
		if r.EndedAt.IsZero() {
			running = append(running, i)
			cs = append(cs, r.claim())
		}
	}
	if len(cs) == 0 {
		return nil
	}
	alive, err := s.claimsAlive(cs)
	if err != nil {
		return err
	}
	for j, i := range running {
		rs[i].Live = alive[j]
	}
	return nil
}

func (s *Store) queryPlanRuns(ctx context.Context, cond string, args ...any) ([]PlanRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+planRunCols+` FROM plan_runs WHERE `+cond+` ORDER BY id`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PlanRun
	for rows.Next() {
		var r PlanRun
		var started string
		var ended sql.NullString
		if err := rows.Scan(&r.ID, &r.RepoRoot, &r.GoalText, &r.Owner, &r.PID, &r.Command, &r.Executable, &started, &ended, &r.GoalID); err != nil {
			return nil, err
		}
		if r.StartedAt, err = parseTime(started); err != nil {
			return nil, fmt.Errorf("plan run %d has an unreadable start time %q: %w", r.ID, started, err)
		}
		if ended.Valid {
			if r.EndedAt, err = parseTime(ended.String); err != nil {
				return nil, fmt.Errorf("plan run %d has an unreadable end time %q: %w", r.ID, ended.String, err)
			}
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
