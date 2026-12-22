package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// The kinds of run hold (RunHold.Kind).
const (
	// RunHoldUnreachable is the kind of run hold set while the agent provider cannot be reached.
	RunHoldUnreachable = "unreachable"
	// RunHoldHost is the kind of run hold set while the host workers run on does not work.
	RunHoldHost = "host"
)

// RunHold is why the runs of a repository wait: Kind names the reason, What what it waits
// on, Since when the hold began and PID the process that set it.
type RunHold struct {
	Kind  string
	What  string
	Since time.Time
	PID   int
}

// SetRunHold records h as the run hold of the repository at root, replacing any earlier one.
func (s *Store) SetRunHold(ctx context.Context, root string, h RunHold) error {
	if root == "" {
		return errors.New("set the run hold: the repository root is empty; pass the root of the git repository")
	}
	if h.Kind != RunHoldUnreachable && h.Kind != RunHoldHost {
		return fmt.Errorf("set the run hold of %s: unknown kind %q; use %q or %q", root, h.Kind, RunHoldUnreachable, RunHoldHost)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO run_holds (repo_root, kind, what, since, pid) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT(repo_root) DO UPDATE SET kind = excluded.kind, what = excluded.what, since = excluded.since, pid = excluded.pid`,
		root, h.Kind, h.What, h.Since.UTC().Format(timeLayout), h.PID); err != nil {
		return fmt.Errorf("set the run hold of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return nil
}

// RunHold returns the run hold of the repository at root; ok is false when it has none.
func (s *Store) RunHold(ctx context.Context, root string) (h RunHold, ok bool, err error) {
	var since string
	err = s.db.QueryRowContext(ctx, `SELECT kind, what, since, pid FROM run_holds WHERE repo_root = ?`, root).
		Scan(&h.Kind, &h.What, &since, &h.PID)
	if errors.Is(err, sql.ErrNoRows) {
		return RunHold{}, false, nil
	}
	if err != nil {
		return RunHold{}, false, fmt.Errorf("read the run hold of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if h.Since, err = parseTime(since); err != nil {
		return RunHold{}, false, fmt.Errorf("the run hold of %s has an unreadable time %q: %w; clear the hold and set it again", root, since, err)
	}
	return h, true, nil
}

// ClearRunHold removes the run hold of the repository at root; clearing none is not an error.
func (s *Store) ClearRunHold(ctx context.Context, root string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM run_holds WHERE repo_root = ?`, root); err != nil {
		return fmt.Errorf("clear the run hold of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return nil
}
