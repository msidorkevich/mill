package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// NotesPR is an open notes pull request of a repository.
type NotesPR struct {
	Number int    `json:"number"`
	Branch string `json:"branch"`
	URL    string `json:"url"`
	Title  string `json:"title"`
}

// RecordMergeCheck records at as the last time merges were checked in the repository at root,
// replacing an earlier time.
func (s *Store) RecordMergeCheck(ctx context.Context, root string, at time.Time) error {
	if root == "" {
		return errors.New("record the merge check: the repository root is empty; pass the root of the git repository")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO repo_state (repo_root, merge_checked_at) VALUES (?, ?)
		ON CONFLICT(repo_root) DO UPDATE SET merge_checked_at = excluded.merge_checked_at`,
		root, at.UTC().Format(timeLayout)); err != nil {
		return fmt.Errorf("record the merge check of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return nil
}

// LastMergeCheck returns the last merge-check time of the repository at root; ok is false
// when none was recorded.
func (s *Store) LastMergeCheck(ctx context.Context, root string) (at time.Time, ok bool, err error) {
	var v sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT merge_checked_at FROM repo_state WHERE repo_root = ?`, root).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !v.Valid) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("read the last merge check of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if at, err = parseTime(v.String); err != nil {
		return time.Time{}, false, fmt.Errorf("the last merge check of %s has an unreadable time %q: %w; record a new merge check to replace it", root, v.String, err)
	}
	return at, true, nil
}

// SetNotesPRs replaces the notes PRs of the repository at root with prs, read at at. An empty
// prs records that there were none.
func (s *Store) SetNotesPRs(ctx context.Context, root string, prs []NotesPR, at time.Time) error {
	if root == "" {
		return errors.New("record the notes PRs: the repository root is empty; pass the root of the git repository")
	}
	b, err := json.Marshal(prs)
	if err != nil {
		return fmt.Errorf("encode the notes PRs of %s: %w; read the list again and retry", root, err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO repo_state (repo_root, notes_prs, notes_prs_at) VALUES (?, ?, ?)
		ON CONFLICT(repo_root) DO UPDATE SET notes_prs = excluded.notes_prs, notes_prs_at = excluded.notes_prs_at`,
		root, string(b), at.UTC().Format(timeLayout)); err != nil {
		return fmt.Errorf("record the notes PRs of %s: %w; check that the mill database is writable and retry", root, err)
	}
	return nil
}

// NotesPRs returns the notes PRs last recorded for the repository at root and when they were
// read; ok is false when no list was recorded.
func (s *Store) NotesPRs(ctx context.Context, root string) (prs []NotesPR, at time.Time, ok bool, err error) {
	var list, read sql.NullString
	err = s.db.QueryRowContext(ctx, `SELECT notes_prs, notes_prs_at FROM repo_state WHERE repo_root = ?`, root).Scan(&list, &read)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !list.Valid) {
		return nil, time.Time{}, false, nil
	}
	if err != nil {
		return nil, time.Time{}, false, fmt.Errorf("read the notes PRs of %s: %w; check that the mill database is readable and retry", root, err)
	}
	if err := json.Unmarshal([]byte(list.String), &prs); err != nil {
		return nil, time.Time{}, false, fmt.Errorf("the notes PRs of %s are corrupt: %w; record the list again to replace it", root, err)
	}
	if at, err = parseTime(read.String); err != nil {
		return nil, time.Time{}, false, fmt.Errorf("the notes PRs of %s have an unreadable time %q: %w; record the list again to replace it", root, read.String, err)
	}
	return prs, at, true, nil
}
