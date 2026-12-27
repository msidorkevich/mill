package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/plan"
)

// FlakyFixGoal is an open goal mill drafted to fix flaky tests: what it fixes and where,
// from its flaky-fix-drafted events and the failures folded into it since.
type FlakyFixGoal struct {
	ID         string
	Status     string
	FlakyNames []FlakyName
	Packages   []string
	TestFiles  []string
	CallPaths  []string
}

// FoldedFailure is a flaky failure folded into an open flaky-fix goal: the failing test, its
// package and test file, the call path it failed in and an excerpt of its log.
type FoldedFailure struct {
	Test     string
	Package  string
	TestFile string
	CallPath string
	Log      string
}

// OpenFlakyFixGoals returns the goals of the store's repository that were drafted as flaky
// fixes (a flaky-fix-drafted event) and are neither landed nor dropped, oldest first. A goal
// whose tasks are all dropped counts as dropped.
func (s *Store) OpenFlakyFixGoals(ctx context.Context) ([]FlakyFixGoal, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT g.id, g.status FROM goals g
		WHERE g.status NOT IN (?, ?) AND `+s.repoCond("g.repo_root")+`
		AND EXISTS (SELECT 1 FROM events e WHERE e.kind = 'flaky-fix-drafted' AND e.goal_id = g.id)
		AND (NOT EXISTS (SELECT 1 FROM tasks t WHERE t.goal_id = g.id)
			OR EXISTS (SELECT 1 FROM tasks t WHERE t.goal_id = g.id AND t.status <> ?))
		ORDER BY g.rowid`, s.withRepo(GoalLanded, GoalDropped, TaskDropped)...)
	if err != nil {
		return nil, fmt.Errorf("read the open flaky-fix goals: %w", err)
	}
	var out []FlakyFixGoal
	for rows.Next() {
		var g FlakyFixGoal
		if err := rows.Scan(&g.ID, &g.Status); err != nil {
			rows.Close()
			return nil, fmt.Errorf("read the open flaky-fix goals: %w", err)
		}
		out = append(out, g)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("read the open flaky-fix goals: %w", err)
	}
	rows.Close()
	// The store has one connection: the goals are read in full before their details.
	for i := range out {
		if err := s.flakyFixDetails(ctx, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// flakyFixDetails fills in what g fixes and where: its flaky_fixes rows, then its
// flaky-fix-drafted and flaky-fix-folded events in order.
func (s *Store) flakyFixDetails(ctx context.Context, g *FlakyFixGoal) error {
	names, err := s.FlakyFixes(ctx, g.ID)
	if err != nil {
		return err
	}
	g.FlakyNames = names
	evs, err := s.queryEvents(ctx, `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
		FROM events WHERE goal_id = ? AND kind IN ('flaky-fix-drafted', 'flaky-fix-folded') ORDER BY seq`, g.ID)
	if err != nil {
		return fmt.Errorf("read the flaky-fix events of goal %s: %w", g.ID, err)
	}
	add := func(list *[]string, vs ...string) {
		for _, v := range vs {
			if v != "" && !slices.Contains(*list, v) {
				*list = append(*list, v)
			}
		}
	}
	for _, e := range evs {
		switch e.Kind {
		case "flaky-fix-drafted":
			var d FlakyFixDraftedData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return fmt.Errorf("goal %s: corrupt flaky-fix-drafted event %d: %w; check the mill database", g.ID, e.Seq, err)
			}
			add(&g.Packages, d.Packages...)
			add(&g.TestFiles, d.TestFiles...)
			add(&g.CallPaths, d.CallPaths...)
		case "flaky-fix-folded":
			var d FlakyFixFoldedData
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return fmt.Errorf("goal %s: corrupt flaky-fix-folded event %d: %w; check the mill database", g.ID, e.Seq, err)
			}
			if top, _, _ := strings.Cut(d.Test, "/"); top != "" {
				if n := (FlakyName{Kind: FlakyTest, Name: top}); !slices.Contains(g.FlakyNames, n) {
					g.FlakyNames = append(g.FlakyNames, n)
				}
			}
			add(&g.Packages, d.Package)
			add(&g.TestFiles, d.TestFile)
			add(&g.CallPaths, d.CallPath)
		}
	}
	return nil
}

// FoldFlakyFailure adds f to the open task of the flaky-fix goal goalID, so that its next
// attempt reads it in the task's spec, and records a flaky-fix-folded event, in one
// transaction. The open task of a draft goal is the first task of its stored plan; of an
// approved goal, its first task that is neither landed nor dropped. It refuses, and changes
// nothing, when the goal is landed or dropped, was not drafted as a flaky fix or has no open
// task.
func (s *Store) FoldFlakyFailure(ctx context.Context, goalID string, f FoldedFailure) error {
	if f.Test == "" && f.Package == "" {
		return fmt.Errorf("fold a flaky failure into goal %s: the failure names no test and no package", goalID)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("fold a flaky failure into goal %s: %w", goalID, err)
	}
	defer tx.Rollback()
	var status, rawPlan string
	err = tx.QueryRowContext(ctx, `SELECT status, plan FROM goals WHERE id = ?`, goalID).Scan(&status, &rawPlan)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("goal %s: %w", goalID, ErrNotFound)
	}
	if err != nil {
		return fmt.Errorf("fold a flaky failure into goal %s: %w", goalID, err)
	}
	if GoalClosed(status) {
		return fmt.Errorf("cannot fold the flaky failure of %s into goal %s: the goal is %s; propose a new fix goal instead",
			foldLabel(f), goalID, status)
	}
	var drafted int
	if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM events WHERE kind = 'flaky-fix-drafted' AND goal_id = ?`,
		goalID).Scan(&drafted); err != nil {
		return fmt.Errorf("fold a flaky failure into goal %s: %w", goalID, err)
	}
	if drafted == 0 {
		return fmt.Errorf("cannot fold the flaky failure of %s into goal %s: mill did not draft it as a flaky fix", foldLabel(f), goalID)
	}
	now := s.ts()
	var taskID string
	if status == GoalDraft {
		var p plan.Plan
		if err := json.Unmarshal([]byte(rawPlan), &p); err != nil {
			return fmt.Errorf("goal %s: corrupt plan: %w; check the mill database", goalID, err)
		}
		if len(p.Tasks) == 0 {
			return fmt.Errorf("cannot fold the flaky failure of %s into goal %s: its plan has no task", foldLabel(f), goalID)
		}
		p.Tasks[0].Spec += foldedSpec(f)
		taskID = goalID + "/" + p.Tasks[0].ID
		raw, err := json.Marshal(p)
		if err != nil {
			return fmt.Errorf("fold a flaky failure into goal %s: marshal plan: %w", goalID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE goals SET plan = ?, updated_at = ? WHERE id = ?`, string(raw), now, goalID); err != nil {
			return fmt.Errorf("fold a flaky failure into goal %s: %w", goalID, err)
		}
	} else {
		var spec string
		err := tx.QueryRowContext(ctx, `SELECT id, spec FROM tasks WHERE goal_id = ? AND status NOT IN (?, ?)
			ORDER BY rowid LIMIT 1`, goalID, TaskLanded, TaskDropped).Scan(&taskID, &spec)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("cannot fold the flaky failure of %s into goal %s: it has no task that is not landed or dropped; propose a new fix goal instead",
				foldLabel(f), goalID)
		}
		if err != nil {
			return fmt.Errorf("fold a flaky failure into goal %s: %w", goalID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE tasks SET spec = ?, updated_at = ? WHERE id = ?`,
			spec+foldedSpec(f), now, taskID); err != nil {
			return fmt.Errorf("fold a flaky failure into task %s: %w", taskID, err)
		}
		if _, err := tx.ExecContext(ctx, `UPDATE goals SET updated_at = ? WHERE id = ?`, now, goalID); err != nil {
			return fmt.Errorf("fold a flaky failure into goal %s: %w", goalID, err)
		}
	}
	if err := s.appendEventTx(ctx, tx, "flaky-fix-folded", goalID, "", FlakyFixFoldedData{
		Task: taskID, Test: f.Test, Package: f.Package, TestFile: f.TestFile, CallPath: f.CallPath, Log: f.Log,
	}); err != nil {
		return fmt.Errorf("record that the flaky failure of %s was folded into goal %s: %w", foldLabel(f), goalID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("fold the flaky failure of %s into goal %s: %w", foldLabel(f), goalID, err)
	}
	return nil
}

// foldLabel names the failing test of f, or its package when it names no test.
func foldLabel(f FoldedFailure) string {
	if f.Test != "" {
		return f.Test
	}
	return "package " + f.Package
}

// foldedSpec is the text FoldFlakyFailure appends to a task's spec for f.
func foldedSpec(f FoldedFailure) string {
	var b strings.Builder
	fmt.Fprintf(&b, "\n\nAnother flaky failure was folded into this goal; fix it too:\n")
	for _, l := range []struct{ name, v string }{
		{"Test", f.Test}, {"Package", f.Package}, {"Test file", f.TestFile}, {"Call path", f.CallPath},
	} {
		if l.v != "" {
			fmt.Fprintf(&b, "- %s: %s\n", l.name, l.v)
		}
	}
	if log := strings.TrimRight(f.Log, "\n"); log != "" {
		b.WriteString("- Log excerpt:\n\n")
		for _, l := range strings.Split(log, "\n") {
			fmt.Fprintf(&b, "    %s\n", l)
		}
	}
	return b.String()
}
