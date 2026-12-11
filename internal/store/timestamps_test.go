package store

import (
	"context"
	"strings"
	"testing"
)

func TestUnreadableTimestampNamesTheRow(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	getTask := func(s *Store) error { _, err := s.GetTask(ctx, "t1"); return err }
	stages := func(s *Store) error { _, err := s.RunningStages(ctx); return err }
	attempts := func(s *Store) error { _, err := s.Attempts(ctx, "t1"); return err }
	claims := func(s *Store) error { _, err := s.ClaimedTasks(ctx); return err }
	branch := func(s *Store) error { _, err := s.GetBranch(ctx, "t1"); return err }
	for name, tc := range map[string]struct {
		update string // sets one timestamp to its argument
		read   func(*Store) error
		row    string
		column string
	}{
		"GetTask created":      {`UPDATE tasks SET created_at = ?`, getTask, "tasks row t1", "created_at"},
		"GetTask updated":      {`UPDATE tasks SET updated_at = ?`, getTask, "tasks row t1", "updated_at"},
		"RunningStages":        {`UPDATE tasks SET updated_at = ?`, stages, "tasks row t1", "updated_at"},
		"Attempts started":     {`UPDATE attempts SET started_at = ?`, attempts, "attempts row 1", "started_at"},
		"Attempts ended":       {`UPDATE attempts SET ended_at = ?`, attempts, "attempts row 1", "ended_at"},
		"ClaimedTasks claimed": {`UPDATE task_claims SET claimed_at = ?`, claims, "task_claims row t1", "claimed_at"},
		"ClaimedTasks since":   {`UPDATE task_claims SET activity_since = ?`, claims, "task_claims row t1", "activity_since"},
		"GetBranch":            {`UPDATE branches SET updated_at = ?`, branch, "branches row t1", "updated_at"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := timestampStore(t)
			if err := tc.read(s); err != nil {
				t.Fatalf("before the timestamp is broken: %v", err)
			}
			timestampExec(t, s, tc.update, "yesterday")
			err := tc.read(s)
			if err == nil {
				t.Fatal("no error for an unreadable timestamp")
			}
			for _, want := range []string{tc.row, tc.column, `"yesterday"`} {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q lacks %q", err, want)
				}
			}
		})
	}
}

func TestEmptyOptionalTimestampsStillLoad(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := timestampStore(t)
	for _, v := range []any{"", nil} {
		timestampExec(t, s, `UPDATE attempts SET ended_at = ?`, v)
		timestampExec(t, s, `UPDATE task_claims SET activity_since = ?`, v)
		atts, err := s.Attempts(ctx, "t1")
		if err != nil || len(atts) != 1 || (atts[0].EndedAt == nil) != (v == nil) {
			t.Errorf("ended_at %v: attempts = %+v, %v", v, atts, err)
		}
		claims, err := s.ClaimedTasks(ctx)
		if err != nil || len(claims) != 1 || !claims["t1"].ActivitySince.IsZero() {
			t.Errorf("activity_since %v: claims = %+v, %v", v, claims, err)
		}
	}
}

// timestampStore is a store with the running task t1, which has a claim, a branch and one
// finished attempt.
func timestampStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	s := claimStore(t, nil, "t1")
	if err := s.ClaimTasks(ctx, Claimer{Owner: "o1", PID: 101, Command: "run", Executable: "mill"}, []string{"t1"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "t1", TaskRunning, PhasePrepare, ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBranch(ctx, Branch{TaskID: "t1", Name: "mill/t/t1", Base: "main", BaseSHA: "sha"}); err != nil {
		t.Fatal(err)
	}
	timestampExec(t, s, `INSERT INTO attempts (id, task_id, n, role, status, started_at, ended_at)
		VALUES (1, 't1', 1, 'implementer', 'ok', ?1, ?1)`, s.ts())
	return s
}

func timestampExec(t *testing.T, s *Store, query string, args ...any) {
	t.Helper()
	if _, err := s.DB().ExecContext(context.Background(), query, args...); err != nil {
		t.Fatal(err)
	}
}
