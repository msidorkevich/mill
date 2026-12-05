package store

import (
	"context"
	"errors"
	"fmt"
)

// repoColumnsVersion is the schema version that added repo_root and repo_remote to goals and
// tasks. Open assigns its repository to the older rows when it applies that migration.
const repoColumnsVersion = 20

// Repo identifies the git repository a goal or task belongs to: its root directory and its
// remote URL ("" when it has none).
type Repo struct {
	Root   string `json:"repo_root,omitempty"`
	Remote string `json:"repo_remote,omitempty"`
}

// String returns the root followed by the remote in parentheses when there is one.
func (r Repo) String() string {
	if r.Remote == "" {
		return r.Root
	}
	return r.Root + " (" + r.Remote + ")"
}

// OtherRepoError is returned when a store scoped to one repository loads a goal or task that
// belongs to another.
type OtherRepoError struct {
	Kind   string // "goal" or "task"
	ID     string
	Root   string
	Remote string
}

func (e *OtherRepoError) Error() string {
	return fmt.Sprintf("%s %s belongs to repository %s; run this command in that repository",
		e.Kind, e.ID, Repo{Root: e.Root, Remote: e.Remote})
}

// otherRepo returns an *OtherRepoError when the store is scoped to a repository and r is a
// different one. Rows without a repository belong to every store.
func (s *Store) otherRepo(kind, id string, r Repo) error {
	if s.repo.Root == "" || r.Root == "" || r.Root == s.repo.Root {
		return nil
	}
	return &OtherRepoError{Kind: kind, ID: id, Root: r.Root, Remote: r.Remote}
}

// Repos lists the distinct repositories that have goals or tasks, ordered by root. A root
// recorded with more than one remote is listed once.
func (s *Store) Repos(ctx context.Context) ([]Repo, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT repo_root, MAX(repo_remote) FROM (
			SELECT repo_root, repo_remote FROM goals WHERE repo_root <> ''
			UNION ALL
			SELECT repo_root, repo_remote FROM tasks WHERE repo_root <> ''
		) GROUP BY repo_root ORDER BY repo_root`)
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	defer rows.Close()
	var out []Repo
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.Root, &r.Remote); err != nil {
			return nil, fmt.Errorf("list repositories: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	return out, nil
}

// AssignRepo sets repo on every goal and task that has no repository and returns how many rows
// it changed.
func (s *Store) AssignRepo(ctx context.Context, repo Repo) (int, error) {
	if repo.Root == "" {
		return 0, errors.New("assign a repository: the repository root is empty; pass the root of the git repository")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("assign repository %s: %w", repo, err)
	}
	defer tx.Rollback()
	total := 0
	for _, table := range []string{"goals", "tasks"} {
		res, err := tx.ExecContext(ctx, `UPDATE `+table+` SET repo_root = ?, repo_remote = ? WHERE repo_root = ''`,
			repo.Root, repo.Remote)
		if err != nil {
			return 0, fmt.Errorf("assign repository %s to %s: %w", repo, table, err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return 0, fmt.Errorf("assign repository %s to %s: %w", repo, table, err)
		}
		total += int(n)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("assign repository %s: %w", repo, err)
	}
	return total, nil
}
