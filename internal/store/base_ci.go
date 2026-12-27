package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"time"
)

// BaseRedWaitPrefix starts the wait reason of a task the scheduler holds because the CI of
// its base branch is red.
const BaseRedWaitPrefix = "base branch red: "

// The states of a base branch's CI (BaseCI.State).
const (
	BaseCIRed     = "red"
	BaseCIGreen   = "green"
	BaseCIPending = "pending"
)

// baseCIMigrationSQL creates the table holding the CI state of each repository's base
// branch (see RecordBaseCI): at most one row per repository root.
const baseCIMigrationSQL = `
CREATE TABLE IF NOT EXISTS base_ci (
	repo_root  TEXT PRIMARY KEY,
	branch     TEXT NOT NULL,
	head_sha   TEXT NOT NULL DEFAULT '',
	state      TEXT NOT NULL,
	checks     TEXT NOT NULL DEFAULT '[]',
	run_url    TEXT NOT NULL DEFAULT '',
	updated_at TEXT NOT NULL
);
`

// BaseCITest is one failing test of a base CI check: its package and name.
type BaseCITest struct {
	Pkg  string `json:"pkg"`
	Name string `json:"name"`
}

// BaseCICheck is one failing check of a base branch's CI run. Named is true when the
// check's failing tests were named (Tests is then the full list).
type BaseCICheck struct {
	Name  string       `json:"name"`
	URL   string       `json:"url"`
	Tests []BaseCITest `json:"tests"`
	Named bool         `json:"named"`
}

// BaseCI is the CI state of a repository's base branch at HeadSHA: State is red, green or
// pending, Checks the failing checks and RunURL the CI run. UpdatedAt is set by the store.
type BaseCI struct {
	Branch    string
	HeadSHA   string
	State     string
	Checks    []BaseCICheck
	RunURL    string
	UpdatedAt time.Time
}

// BaseCI returns the stored base CI state of the repository at root; ok is false when it
// has none.
func (s *Store) BaseCI(ctx context.Context, root string) (b BaseCI, ok bool, err error) {
	b, ok, err = baseCIQuery(ctx, s.db, root)
	if err != nil {
		return BaseCI{}, false, fmt.Errorf("read the base CI state of %s: %w; check that the mill database is readable and retry", root, err)
	}
	return b, ok, nil
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func baseCIQuery(ctx context.Context, q rowQuerier, root string) (BaseCI, bool, error) {
	var b BaseCI
	var checks, updated string
	err := q.QueryRowContext(ctx, `SELECT branch, head_sha, state, checks, run_url, updated_at FROM base_ci WHERE repo_root = ?`, root).
		Scan(&b.Branch, &b.HeadSHA, &b.State, &checks, &b.RunURL, &updated)
	if errors.Is(err, sql.ErrNoRows) {
		return BaseCI{}, false, nil
	}
	if err != nil {
		return BaseCI{}, false, err
	}
	if err := json.Unmarshal([]byte(checks), &b.Checks); err != nil {
		return BaseCI{}, false, fmt.Errorf("unreadable checks %q: %w", checks, err)
	}
	if b.UpdatedAt, err = parseTime(updated); err != nil {
		return BaseCI{}, false, fmt.Errorf("unreadable time %q: %w", updated, err)
	}
	return b, true, nil
}

// RecordBaseCI stores b as the base CI state of the repository at root and returns whether
// the stored state changed. In the same transaction it appends base-red when b is red and no
// base-red event exists yet for root and b's head, and base-green when the stored state was
// red and b is green. A pending b records no event and never replaces a red row of the same
// head.
func (s *Store) RecordBaseCI(ctx context.Context, root string, b BaseCI) (changed bool, err error) {
	if root == "" {
		return false, errors.New("record the base CI state: the repository root is empty; pass the root of the git repository")
	}
	if b.State != BaseCIRed && b.State != BaseCIGreen && b.State != BaseCIPending {
		return false, fmt.Errorf("record the base CI state of %s: unknown state %q; use %q, %q or %q", root, b.State, BaseCIRed, BaseCIGreen, BaseCIPending)
	}
	checks := b.Checks
	if checks == nil {
		checks = []BaseCICheck{}
	}
	checksJSON, err := json.Marshal(checks)
	if err != nil {
		return false, fmt.Errorf("record the base CI state of %s: marshal checks: %w", root, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("record the base CI state of %s: %w; check that the mill database is writable and retry", root, err)
	}
	defer tx.Rollback()
	old, had, err := baseCIQuery(ctx, tx, root)
	if err != nil {
		return false, fmt.Errorf("read the base CI state of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if b.State == BaseCIPending && had && old.State == BaseCIRed && old.HeadSHA == b.HeadSHA {
		return false, nil
	}
	oldChecks := old.Checks
	if oldChecks == nil {
		oldChecks = []BaseCICheck{}
	}
	changed = !had || old.Branch != b.Branch || old.HeadSHA != b.HeadSHA || old.State != b.State ||
		old.RunURL != b.RunURL || !reflect.DeepEqual(oldChecks, checks)
	if _, err := tx.ExecContext(ctx, `INSERT INTO base_ci (repo_root, branch, head_sha, state, checks, run_url, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(repo_root) DO UPDATE SET branch = excluded.branch, head_sha = excluded.head_sha, state = excluded.state,
			checks = excluded.checks, run_url = excluded.run_url, updated_at = excluded.updated_at`,
		root, b.Branch, b.HeadSHA, b.State, string(checksJSON), b.RunURL, s.ts()); err != nil {
		return false, fmt.Errorf("record the base CI state of %s: %w; check that the mill database is writable and retry", root, err)
	}
	switch {
	case b.State == BaseCIRed:
		var n int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'base-red'
			AND json_extract(data, '$.root') = ? AND json_extract(data, '$.head_sha') = ?`, root, b.HeadSHA).Scan(&n); err != nil {
			return false, fmt.Errorf("look for a base-red event of %s at %s: %w; check that the mill database is readable and retry", root, b.HeadSHA, err)
		}
		if n == 0 {
			if err := s.appendEventTx(ctx, tx, "base-red", "", "", BaseRedData{
				Branch: b.Branch, HeadSHA: b.HeadSHA, Checks: checks, RunURL: b.RunURL, Root: root,
			}); err != nil {
				return false, err
			}
		}
	case b.State == BaseCIGreen && had && old.State == BaseCIRed:
		if err := s.appendEventTx(ctx, tx, "base-green", "", "", BaseGreenData{
			Branch: b.Branch, HeadSHA: b.HeadSHA, Root: root,
		}); err != nil {
			return false, err
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("record the base CI state of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return changed, nil
}
