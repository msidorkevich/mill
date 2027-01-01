package store

import (
	"context"
	"fmt"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// scsRunning queues a command on task and claims it for c.
func scsRunning(t *testing.T, s *Store, task string, c Claimer) int64 {
	t.Helper()
	id, _ := kwQueue(t, s, CommandRetryHeld, task, kwcAt)
	if w, ok := kwcClaim(t, s, c, kwcAt); !ok || w.ID != id {
		t.Fatalf("claimed %+v, %v; want command %d", w, ok, id)
	}
	return id
}

func scsSet(t *testing.T, s *Store, id int64, holder, step string, at time.Time) {
	t.Helper()
	if err := s.SetCommandStep(context.Background(), id, holder, step, at); err != nil {
		t.Fatal(err)
	}
}

func scsByID(t *testing.T, s *Store, id int64) Command {
	t.Helper()
	w, err := s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// scsStored returns the step columns of command id, step_since "<null>" when NULL.
func scsStored(t *testing.T, s *Store, id int64) (step, since string) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT step, COALESCE(step_since, '<null>') FROM commands WHERE id = ?`, id).Scan(&step, &since); err != nil {
		t.Fatalf("read the step of command %d: %v", id, err)
	}
	return step, since
}

func scsWantCleared(t *testing.T, s *Store, id int64) {
	t.Helper()
	if step, since := scsStored(t, s, id); step != "" || since != "<null>" {
		t.Errorf("command %d step %q since %q; want both cleared", id, step, since)
	}
}

func TestCommandStepIsReadBackByTheQueueAndByID(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	c := kwcClaimer(101)
	id := scsRunning(t, s, "a", c)
	at := kwcAt.Add(time.Minute)
	scsSet(t, s, id, c.Owner, "running the gate", at)
	ws, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 {
		t.Fatalf("queue = %+v; want one command", ws)
	}
	for _, w := range []Command{ws[0], scsByID(t, s, id)} {
		if w.Step != "running the gate" || !w.StepSince.Equal(at) {
			t.Errorf("step %q since %v; want %q since %v", w.Step, w.StepSince, "running the gate", at)
		}
	}
}

func TestCommandStepEmptyClearsTheStepAndItsStart(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	c := kwcClaimer(101)
	id := scsRunning(t, s, "a", c)
	scsSet(t, s, id, c.Owner, "running the gate", kwcAt)
	scsSet(t, s, id, c.Owner, "", kwcAt.Add(time.Minute))
	if w := scsByID(t, s, id); w.Step != "" || !w.StepSince.IsZero() {
		t.Errorf("step %q since %v; want none", w.Step, w.StepSince)
	}
	scsWantCleared(t, s, id)
}

func TestCommandStepRefusesACommandNotRunningForTheHolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b", "c")
	c := kwcClaimer(101)
	held := scsRunning(t, s, "a", c)
	scsSet(t, s, held, c.Owner, "kept", kwcAt)
	ended := scsRunning(t, s, "b", c)
	if err := s.FinishCommand(ctx, ended, CommandDone, "ok", "", kwcAt); err != nil {
		t.Fatal(err)
	}
	queued, _ := kwQueue(t, s, CommandRetryHeld, "c", kwcAt)
	before := []Command{scsByID(t, s, held), scsByID(t, s, ended), scsByID(t, s, queued)}
	for _, tc := range []struct {
		name   string
		id     int64
		holder string
	}{
		{"queued", queued, c.Owner},
		{"ended", ended, c.Owner},
		{"unknown", 9999, c.Owner},
		{"another holder", held, "someone else"},
	} {
		for _, step := range []string{"new", ""} {
			if err := s.SetCommandStep(ctx, tc.id, tc.holder, step, kwcAt.Add(time.Hour)); err == nil {
				t.Errorf("%s: SetCommandStep(%q) succeeded; want an error", tc.name, step)
			}
		}
	}
	after := []Command{scsByID(t, s, held), scsByID(t, s, ended), scsByID(t, s, queued)}
	if !reflect.DeepEqual(before, after) {
		t.Errorf("commands changed:\n before %+v\n after  %+v", before, after)
	}
}

func TestCommandStepIsClearedWhenTheCommandEndsOrIsRequeued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for name, end := range map[string]func(*Store, int64) error{
		"finish":  func(s *Store, id int64) error { return s.FinishCommand(ctx, id, CommandDone, "ok", "", kwcAt) },
		"fail":    func(s *Store, id int64) error { return s.FinishCommand(ctx, id, CommandFailed, "no", "", kwcAt) },
		"skip":    func(s *Store, id int64) error { return s.SkipCommand(ctx, id, "not needed", kwcAt) },
		"requeue": func(s *Store, id int64) error { return s.RequeueCommand(ctx, id) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			s := claimStore(t, nil, "a")
			c := kwcClaimer(101)
			id := scsRunning(t, s, "a", c)
			scsSet(t, s, id, c.Owner, "running the gate", kwcAt)
			if err := end(s, id); err != nil {
				t.Fatal(err)
			}
			scsWantCleared(t, s, id)
		})
	}
}

func TestCommandStepIsClearedWhenADeadHoldersCommandIsRequeued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dead := map[int]bool{}
	s := claimStore(t, dead, "a")
	crashed := kwcClaimer(201)
	id := scsRunning(t, s, "a", crashed)
	scsSet(t, s, id, crashed.Owner, "running the gate", kwcAt)
	dead[201] = true
	// A live claimer holds the task, so the recovered command stays queued.
	if err := s.ClaimTasks(ctx, kwcClaimer(301), []string{"a"}); err != nil {
		t.Fatal(err)
	}
	if _, ok := kwcClaim(t, s, kwcClaimer(101), kwcAt.Add(time.Hour)); ok {
		t.Fatal("took the command whose task a live claimer holds")
	}
	if state, _ := kwcState(t, s, id); state != CommandQueued {
		t.Fatalf("command %d = %s, want queued", id, state)
	}
	scsWantCleared(t, s, id)
}

// scsMigrationIndex returns the index of the migration that adds the step columns: the first
// after which commands has them.
func scsMigrationIndex(t *testing.T) int {
	t.Helper()
	for i := range migrations {
		s, err := openWith(context.Background(), filepath.Join(t.TempDir(), "mill.db"), migrations[:i+1])
		if err != nil {
			t.Fatal(err)
		}
		var n int
		err = s.DB().QueryRow(`SELECT count(*) FROM pragma_table_info('commands') WHERE name = 'step'`).Scan(&n)
		if cerr := s.Close(); cerr != nil {
			t.Fatal(cerr)
		}
		if err != nil {
			t.Fatal(err)
		}
		if n > 0 {
			return i
		}
	}
	t.Fatal("no migration adds commands.step")
	return 0
}

func TestCommandStepMigrationKeepsQueuedAndRunningCommands(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := scsMigrationIndex(t)
	if !migrations[i].Additive {
		t.Fatalf("migration %d (step) is not additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range []struct{ key, status string }{{"q", CommandQueued}, {"r", CommandRunning}} {
		if _, err := old.DB().Exec(`INSERT INTO commands (kind, key, status, queued_at) VALUES (?, ?, ?, ?)`,
			CommandGate, r.key, r.status, kwcAt.Format(timeLayout)); err != nil {
			t.Fatal(err)
		}
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	// The second round opens a database set back to before the migration that keeps the columns.
	for round := 1; round <= 2; round++ {
		s, err := Open(ctx, path, Options{Now: func() time.Time { return fixed }})
		if err != nil {
			t.Fatalf("open %d: %v", round, err)
		}
		ws, err := s.CommandQueue(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(ws) != 2 || ws[0].Key != "q" || ws[0].State != CommandQueued || ws[1].Key != "r" || ws[1].State != CommandRunning {
			t.Errorf("open %d: queue = %+v; want q queued and r running", round, ws)
		}
		for _, w := range ws {
			if w.Step != "" || !w.StepSince.IsZero() {
				t.Errorf("open %d: %s has step %q since %v; want none", round, w.Key, w.Step, w.StepSince)
			}
		}
		if _, err := s.DB().Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i)); err != nil {
			t.Fatal(err)
		}
		if err := s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}
