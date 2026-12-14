package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Kinds of a FlakyName.
const (
	FlakyTest    = "test"
	FlakyCommand = "command"
)

// FlakyName is what a fix goal fixes: a flaky test, named without its subtest part, or a
// gate command that is flaky as a whole.
type FlakyName struct {
	Kind string // FlakyTest or FlakyCommand
	Name string
}

// ProposeFlakyFix returns the goal that fixes each of names, seen flaky in task taskID. When
// some names have no open fix goal, it creates one draft goal for exactly those and returns
// its id as created; build gets them in the order of names and returns the goal's title and
// plan. Everything happens in one transaction, so of two processes one creates the goal and
// the other finds it; build must not use the store, which has one connection.
//
// A fix goal is open while it exists, has not landed and is a draft or has a task that is
// not dropped.
func (s *Store) ProposeFlakyFix(ctx context.Context, taskID string, names []FlakyName,
	build func(missing []FlakyName) (title string, plan json.RawMessage, err error)) (goals map[FlakyName]string, created string, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, "", fmt.Errorf("propose a fix goal: %w", err)
	}
	defer tx.Rollback()
	goals = map[FlakyName]string{}
	var missing []FlakyName
	for _, n := range names {
		if _, ok := goals[n]; ok {
			continue
		}
		var id string
		err := tx.QueryRowContext(ctx, `SELECT f.goal_id FROM flaky_fixes f JOIN goals g ON g.id = f.goal_id
			WHERE f.repo_root = ? AND f.kind = ? AND f.name = ? AND g.status <> ?
			AND (g.status = ? OR EXISTS (SELECT 1 FROM tasks t WHERE t.goal_id = g.id AND t.status <> ?))
			ORDER BY f.rowid LIMIT 1`,
			s.repo.Root, n.Kind, n.Name, GoalLanded, GoalDraft, TaskDropped).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			missing = append(missing, n)
		case err != nil:
			return nil, "", fmt.Errorf("read the fix goal of flaky %s %s: %w", n.Kind, n.Name, err)
		}
		goals[n] = id
	}
	if len(missing) == 0 {
		return goals, "", nil
	}
	title, p, err := build(missing)
	if err != nil {
		return nil, "", err
	}
	if created, err = s.createGoalTx(ctx, tx, title, p); err != nil {
		return nil, "", err
	}
	for _, n := range missing {
		if _, err := tx.ExecContext(ctx, `INSERT INTO flaky_fixes (repo_root, name, kind, goal_id, first_task, created_at)
			VALUES (?, ?, ?, ?, ?, ?)`, s.repo.Root, n.Name, n.Kind, created, taskID, s.ts()); err != nil {
			return nil, "", fmt.Errorf("record that goal %s fixes flaky %s %s: %w", created, n.Kind, n.Name, err)
		}
		goals[n] = created
	}
	if err := tx.Commit(); err != nil {
		return nil, "", fmt.Errorf("create goal %s: %w", created, err)
	}
	return goals, created, nil
}

// LandedFlakyFix returns the newest landed goal that fixes n, "" when none has landed or
// another one is open (see ProposeFlakyFix).
func (s *Store) LandedFlakyFix(ctx context.Context, n FlakyName) (string, error) {
	var id string
	err := s.db.QueryRowContext(ctx, `SELECT f.goal_id FROM flaky_fixes f JOIN goals g ON g.id = f.goal_id
		WHERE f.repo_root = ? AND f.kind = ? AND f.name = ? AND g.status = ?
		AND NOT EXISTS (SELECT 1 FROM flaky_fixes o JOIN goals og ON og.id = o.goal_id
			WHERE o.repo_root = f.repo_root AND o.kind = f.kind AND o.name = f.name AND og.status <> ?
			AND (og.status = ? OR EXISTS (SELECT 1 FROM tasks t WHERE t.goal_id = og.id AND t.status <> ?)))
		ORDER BY f.rowid DESC LIMIT 1`,
		s.repo.Root, n.Kind, n.Name, GoalLanded, GoalLanded, GoalDraft, TaskDropped).Scan(&id)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("read the landed fix goal of flaky %s %s: %w", n.Kind, n.Name, err)
	}
	return id, nil
}

// LandedCommit is the commit recorded by the latest task-landed event of task id (for an
// ancestor landing, the base-branch commit); "" when no event records one.
func (s *Store) LandedCommit(ctx context.Context, id string) (string, error) {
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the events of %s to find the commit it landed in: %w", id, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "task-landed" {
			continue
		}
		var d struct {
			Commit string `json:"commit"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", fmt.Errorf("corrupt task-landed event %d of %s: %w", evs[i].Seq, id, err)
		}
		return d.Commit, nil
	}
	return "", nil
}

// FlakyFixes returns what goal goalID was created to fix, whatever its status; none when it
// is no fix goal.
func (s *Store) FlakyFixes(ctx context.Context, goalID string) ([]FlakyName, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT kind, name FROM flaky_fixes WHERE goal_id = ? ORDER BY rowid`, goalID)
	if err != nil {
		return nil, fmt.Errorf("read what goal %s fixes: %w", goalID, err)
	}
	defer rows.Close()
	var out []FlakyName
	for rows.Next() {
		var n FlakyName
		if err := rows.Scan(&n.Kind, &n.Name); err != nil {
			return nil, fmt.Errorf("read what goal %s fixes: %w", goalID, err)
		}
		out = append(out, n)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read what goal %s fixes: %w", goalID, err)
	}
	return out, nil
}

// CountGateFlaky counts the gate-flaky events of the store's repository that name n: the test
// or one of its subtests, or the command. A beforeSeq above 0 counts only the events before
// that one.
func (s *Store) CountGateFlaky(ctx context.Context, n FlakyName, beforeSeq int64) (int, error) {
	const data = `CASE WHEN json_valid(e.data) THEN e.data ELSE '{}' END`
	names := `EXISTS (SELECT 1 FROM json_each(` + data + `, '$.commands') c WHERE c.value = ?)`
	args := []any{beforeSeq, beforeSeq, n.Name}
	if n.Kind == FlakyTest {
		names = `EXISTS (SELECT 1 FROM json_each(` + data + `, '$.tests') c, json_each(c.value) t
			WHERE t.value = ? OR substr(t.value, 1, length(?) + 1) = ? || '/')`
		args = append(args, n.Name, n.Name)
	}
	var count int
	err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM events e
		WHERE e.kind = 'gate-flaky' AND (? <= 0 OR e.seq < ?) AND `+names+` AND `+s.repoTaskCond("e.task_id"),
		s.withRepo(args...)...).Scan(&count)
	if err != nil {
		return 0, fmt.Errorf("count the gates in which %s %s was flaky: %w", n.Kind, n.Name, err)
	}
	return count, nil
}

// FlakyHeldFor returns what task taskID is held for, read from its latest gate-flaky-blocked
// event: the flaky tests (without their subtest part) and the commands whose tests are not
// known, in the order of the event's commands, and the goals that fix them. Both are empty
// when the task has no such event.
func (s *Store) FlakyHeldFor(ctx context.Context, taskID string) (names []FlakyName, goals []string, err error) {
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return nil, nil, fmt.Errorf("read the events of %s to find what it is held for: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "gate-flaky-blocked" {
			continue
		}
		var d GateFlakyBlockedData
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return nil, nil, fmt.Errorf("task %s: corrupt gate-flaky-blocked event %d: %w; check the mill database", taskID, evs[i].Seq, err)
		}
		add := func(n FlakyName) {
			if !slices.Contains(names, n) {
				names = append(names, n)
			}
		}
		for _, c := range d.Commands {
			known := false
			for _, t := range d.Tests[c] {
				if strings.HasPrefix(t, "pkg:") {
					continue // a package that failed without a failing test
				}
				top, _, _ := strings.Cut(t, "/")
				if top == "" {
					top = t
				}
				add(FlakyName{Kind: FlakyTest, Name: top})
				known = true
			}
			if !known {
				add(FlakyName{Kind: FlakyCommand, Name: c})
			}
		}
		return names, append(d.Goals, d.Landed...), nil
	}
	return nil, nil, nil
}
