// Package store is mill's SQLite state: goals, tasks, attempts, branches and an
// append-only event log (ST1–ST3).
//
// Only mill writes this database. Large outputs (logs, diffs, agent results) live as files
// under .mill/runs/ and are referenced by path.
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite" // registers the "sqlite" driver
)

// Store is an open mill database.
type Store struct {
	db  *sql.DB
	now func() time.Time
	// alive is the injected per-claim liveness check; nil means the default batched check.
	alive    func(TaskClaim) (bool, error)
	commands func(pids []int) (map[int]string, error)
	// repo is the repository the store is scoped to; an empty Root means all repositories.
	repo Repo
	// known is the number of migrations the store opened with: the schema version this
	// binary knows (see CheckSchema).
	known int
}

// Options configure Open.
type Options struct {
	// Now returns the current time. Defaults to time.Now. Tests inject a fixed clock.
	Now func() time.Time
	// ClaimAlive reports whether the process holding a task claim is still running it.
	// Defaults to a check that the pid exists and still runs the claiming mill command.
	ClaimAlive func(TaskClaim) (bool, error)
	// ProcessCommands returns the command line of each of pids that is running; a pid
	// missing from the map is not running. The default liveness check calls it once per
	// pass over claims or gate slots. Defaults to one ps call. Ignored when ClaimAlive is set.
	ProcessCommands func(pids []int) (map[int]string, error)
	// Repo is the repository the store works in. New goals and tasks record it, and when
	// Root is set the store lists and loads only that repository's goals and tasks. When Open
	// adds the repository columns it assigns Repo to the existing goals and tasks.
	Repo Repo
	// Log receives one line per backup Open takes before migrating. nil means no output.
	Log io.Writer
	// migrations replaces the schema migrations. Defaults to the first LatestVersion
	// entries of the package list. Tests inject longer or shorter lists.
	migrations []migration
}

// Open opens (or creates) the database at path, enables WAL mode and applies pending
// migrations. A database that already has a schema is first backed up to
// <dir of path>/backups/mill-v<old>-to-v<new>-<ts>.db; if that fails nothing is migrated.
func Open(ctx context.Context, path string, opts Options) (*Store, error) {
	return openFrom(ctx, path, opts, testTemplateInUse.Load())
}

// openFrom is Open that starts a missing database from template. Outside tests template is nil
// (see UseTestTemplate).
func openFrom(ctx context.Context, path string, opts Options, template *testTemplate) (*Store, error) {
	if template != nil && opts.migrations == nil {
		if err := template.place(ctx, path); err != nil {
			return nil, err
		}
	}
	// The driver runs every _pragma on each connection it opens, so a connection the pool
	// reopens also gets busy_timeout. busy_timeout only waits for the lock; a transaction
	// that keeps the write lock for a long time can still exceed it (see tryGateSlot).
	q := url.Values{}
	q.Add("_pragma", "journal_mode(WAL)")
	q.Add("_pragma", "foreign_keys(1)")
	q.Add("_pragma", "busy_timeout(5000)")
	q.Add("_pragma", "synchronous(NORMAL)")
	q.Set("_txlock", "immediate")
	dsn := "file:" + path + "?" + q.Encode()

	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", path, err)
	}
	// One writer at a time; SQLite serializes writes anyway and this avoids SQLITE_BUSY churn.
	db.SetMaxOpenConns(1)

	s := &Store{db: db, now: opts.Now, alive: opts.ClaimAlive, commands: opts.ProcessCommands, repo: opts.Repo}
	if s.now == nil {
		s.now = time.Now
	}
	if s.commands == nil {
		s.commands = psCommands
	}
	list := opts.migrations
	if list == nil {
		list = migrations[:LatestVersion]
	}
	s.known = len(list)
	backup := func(old, new int) error {
		dst, err := s.Backup(ctx, filepath.Join(filepath.Dir(path), "backups"), MigrationBackupName(old, new, s.now()))
		if err != nil {
			return err
		}
		if opts.Log != nil {
			if _, err := fmt.Fprintf(opts.Log, "Backed up %s to %s before migrating v%d to v%d\n", path, dst, old, new); err != nil {
				return fmt.Errorf("report the backup %s: %w", dst, err)
			}
		}
		return nil
	}
	before, err := s.SchemaVersion(ctx)
	if err != nil {
		db.Close()
		return nil, fmt.Errorf("read schema version of %s: %w", path, err)
	}
	// The "-" suffix keeps the lock file under the mill.db-* pattern of .mill/.gitignore,
	// like the -wal and -shm files.
	if err := s.migrate(ctx, list, path+"-migrate.lock", backup); err != nil {
		db.Close()
		return nil, err
	}
	if opts.Repo.Root != "" && before < repoColumnsVersion && len(list) >= repoColumnsVersion {
		if _, err := s.AssignRepo(ctx, opts.Repo); err != nil {
			db.Close()
			return nil, fmt.Errorf("record the repository of existing goals and tasks in %s: %w", path, err)
		}
	}
	return s, nil
}

// Close closes the database.
func (s *Store) Close() error { return s.db.Close() }

// DB exposes the handle for packages that own their own queries (and for tests).
func (s *Store) DB() *sql.DB { return s.db }

// JournalMode returns SQLite's journal mode ("wal" when Open succeeded).
func (s *Store) JournalMode(ctx context.Context) (string, error) {
	var mode string
	err := s.db.QueryRowContext(ctx, "PRAGMA journal_mode").Scan(&mode)
	return mode, err
}

// SchemaVersion returns the applied schema version.
func (s *Store) SchemaVersion(ctx context.Context) (int, error) {
	var v int
	err := s.db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&v)
	return v, err
}

// Event is one entry of the append-only log. Seq is the ordering authority, not At.
type Event struct {
	Seq    int64           `json:"seq"`
	At     time.Time       `json:"at"`
	Kind   string          `json:"kind"`
	GoalID string          `json:"goal_id,omitempty"`
	TaskID string          `json:"task_id,omitempty"`
	Data   json.RawMessage `json:"data"`
}

// AppendEvent writes an event and returns its sequence number. Data may be nil.
func (s *Store) AppendEvent(ctx context.Context, kind, goalID, taskID string, data any) (int64, error) {
	if kind == "" {
		return 0, errors.New("event kind must not be empty")
	}
	payload := []byte("{}")
	if data != nil {
		b, err := json.Marshal(data)
		if err != nil {
			return 0, fmt.Errorf("marshal event data: %w", err)
		}
		payload = b
	}
	if kind == "task-restacked" && taskID != "" {
		// A recorded restack ends the task's wait to restack (see SetRestackWait).
		return s.appendRestackedEvent(ctx, goalID, taskID, string(payload))
	}
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO events (at, kind, goal_id, task_id, data) VALUES (?, ?, ?, ?, ?)`,
		s.ts(), kind, nullable(goalID), nullable(taskID), string(payload))
	if err != nil {
		return 0, fmt.Errorf("append event %s: %w", kind, err)
	}
	return res.LastInsertId()
}

// Events returns up to limit events with seq > afterSeq, in seq order. limit <= 0 means all.
func (s *Store) Events(ctx context.Context, afterSeq int64, limit int) ([]Event, error) {
	q := `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
	      FROM events WHERE seq > ? ORDER BY seq`
	args := []any{afterSeq}
	if limit > 0 {
		q += " LIMIT ?"
		args = append(args, limit)
	}
	return s.queryEvents(ctx, q, args...)
}

// LatestEvent returns the newest event of the given kind. The bool is false when there is none.
func (s *Store) LatestEvent(ctx context.Context, kind string) (Event, bool, error) {
	evs, err := s.queryEvents(ctx, `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
	      FROM events WHERE kind = ? ORDER BY seq DESC LIMIT 1`, kind)
	if err != nil {
		return Event{}, false, fmt.Errorf("read the latest %s event: %w", kind, err)
	}
	if len(evs) == 0 {
		return Event{}, false, nil
	}
	return evs[0], true, nil
}

func (s *Store) queryEvents(ctx context.Context, q string, args ...any) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Event
	for rows.Next() {
		var e Event
		var at, data string
		if err := rows.Scan(&e.Seq, &at, &e.Kind, &e.GoalID, &e.TaskID, &data); err != nil {
			return nil, err
		}
		t, err := parseTime(at)
		if err != nil {
			return nil, fmt.Errorf("event %d: bad timestamp %q: %w", e.Seq, at, err)
		}
		e.At = t
		e.Data = json.RawMessage(data)
		out = append(out, e)
	}
	return out, rows.Err()
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// timeLayout is the one layout the store writes timestamps in: UTC with a 9-digit fraction that
// is never trimmed, so text order equals chronological order.
const timeLayout = "2006-01-02T15:04:05.000000000Z"

// parseTime reads a stored timestamp in timeLayout or the older RFC3339Nano form.
func parseTime(s string) (time.Time, error) {
	if t, err := time.Parse(timeLayout, s); err == nil {
		return t, nil
	}
	return time.Parse(time.RFC3339Nano, s)
}

// rowTime is parseTime for a column of the row id of table; its error names them and s.
func rowTime(table string, id any, column, s string) (time.Time, error) {
	t, err := parseTime(s)
	if err != nil {
		return time.Time{}, fmt.Errorf("%s row %v: bad %s %q: %w", table, id, column, s, err)
	}
	return t, nil
}
