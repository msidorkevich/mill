package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
)

// cpuMigrationIndex is the index in migrations of the migration that adds attempts.cpu_ms.
func cpuMigrationIndex(t *testing.T) int {
	t.Helper()
	want := reflect.ValueOf(addCPUColumn).Pointer()
	for i, m := range migrations[:LatestVersion] {
		if m.Backfill != nil && reflect.ValueOf(m.Backfill).Pointer() == want {
			return i
		}
	}
	t.Fatal("no migration adds attempts.cpu_ms")
	return -1
}

// cpuStartAttempts creates a goal with task g1/t0 and starts n implementer attempts of it,
// finishing each; it returns their ids in order.
func cpuStartAttempts(t *testing.T, s *Store, n int) []int64 {
	t.Helper()
	ctx := context.Background()
	reserveGoal(t, s, 1)
	var ids []int64
	for i := 1; i <= n; i++ {
		id, err := s.StartAttempt(ctx, "g1/t0", i, RoleImplementer)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.FinishAttempt(ctx, id, "failed", budget.Usage{}, false, "", ""); err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	return ids
}

// cpuAttempt reads attempt id of g1/t0.
func cpuAttempt(t *testing.T, s *Store, id int64) Attempt {
	t.Helper()
	as, err := s.Attempts(context.Background(), "g1/t0")
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.ID == id {
			return a
		}
	}
	t.Fatalf("attempt %d not found in %+v", id, as)
	return Attempt{}
}

func TestCPUTimeRecordedOnAttemptIsReadBack(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	ids := cpuStartAttempts(t, s, 1)
	if err := s.SetAttemptCPU(ctx, ids[0], 2500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	a := cpuAttempt(t, s, ids[0])
	if a.CPU == nil || *a.CPU != 2500*time.Millisecond {
		t.Fatalf("CPU = %v, want 2.5s", a.CPU)
	}
}

func TestCPUTimeZeroIsKnownNotUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	ids := cpuStartAttempts(t, s, 1)
	if err := s.SetAttemptCPU(ctx, ids[0], 0); err != nil {
		t.Fatal(err)
	}
	if a := cpuAttempt(t, s, ids[0]); a.CPU == nil || *a.CPU != 0 {
		t.Fatalf("CPU = %v, want a known 0", a.CPU)
	}
	c, err := s.TaskCPUTime(ctx, "g1/t0")
	if err != nil {
		t.Fatal(err)
	}
	if c != (TaskCPU{Recorded: 1}) || !c.Complete() {
		t.Fatalf("TaskCPUTime = %+v, want one recorded attempt with 0 CPU", c)
	}
}

func TestCPUTimeOfAttemptWithoutRecordIsUnknown(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ids := cpuStartAttempts(t, s, 1)
	a := cpuAttempt(t, s, ids[0])
	if a.CPU != nil {
		t.Fatalf("CPU = %v; want unknown (nil)", a.CPU)
	}
}

func TestCPUTimeIsClearedWhenAnAttemptRowIsReused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	reserveGoal(t, s, 1)
	id, err := s.StartAttempt(ctx, "g1/t0", 1, RoleImplementer)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetAttemptCPU(ctx, id, time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, id, "rate_limited", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	again, err := s.StartAttempt(ctx, "g1/t0", 1, RoleImplementer)
	if err != nil {
		t.Fatal(err)
	}
	if again != id {
		t.Fatalf("restart used row %d, want reused row %d", again, id)
	}
	if a := cpuAttempt(t, s, id); a.CPU != nil {
		t.Fatalf("CPU = %v after the row was reused, want unknown", *a.CPU)
	}
}

func TestCPUTimeTaskTotalSumsKnownAndCountsUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	ids := cpuStartAttempts(t, s, 3)
	if err := s.SetAttemptCPU(ctx, ids[0], 1500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAttemptCPU(ctx, ids[2], 3*time.Second); err != nil {
		t.Fatal(err)
	}
	want := TaskCPU{Known: 4500 * time.Millisecond, Recorded: 2, Unknown: 1}
	c, err := s.TaskCPUTime(ctx, "g1/t0")
	if err != nil {
		t.Fatal(err)
	}
	if c != want || c.Complete() {
		t.Fatalf("TaskCPUTime = %+v (complete %v), want %+v, incomplete", c, c.Complete(), want)
	}
	all, err := s.TaskCPUTimes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(all, map[string]TaskCPU{"g1/t0": want}) {
		t.Fatalf("TaskCPUTimes = %+v, want g1/t0: %+v", all, want)
	}
	stats, err := s.TaskAttemptStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := stats["g1/t0"].CPU; got != want {
		t.Fatalf("TaskAttemptStats CPU = %+v, want %+v", got, want)
	}
	goalStats, err := s.GoalAttemptStats(ctx, []string{"g1"})
	if err != nil {
		t.Fatal(err)
	}
	if got := goalStats["g1/t0"].CPU; got != want {
		t.Fatalf("GoalAttemptStats CPU = %+v, want %+v", got, want)
	}

	if err := s.SetAttemptCPU(ctx, ids[1], 500*time.Millisecond); err != nil {
		t.Fatal(err)
	}
	c, err = s.TaskCPUTime(ctx, "g1/t0")
	if err != nil {
		t.Fatal(err)
	}
	if c != (TaskCPU{Known: 5 * time.Second, Recorded: 3}) || !c.Complete() {
		t.Fatalf("TaskCPUTime = %+v, want 5s over 3 recorded attempts, complete", c)
	}
}

func TestCPUTimeTaskTotalWithoutAttemptsIsEmpty(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	reserveGoal(t, s, 1)
	c, err := s.TaskCPUTime(ctx, "g1/t0")
	if err != nil {
		t.Fatal(err)
	}
	if c != (TaskCPU{}) {
		t.Fatalf("TaskCPUTime = %+v, want zero", c)
	}
	all, err := s.TaskCPUTimes(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("TaskCPUTimes = %+v, want empty", all)
	}
}

func TestCPUTimeRefusesUnknownAttemptAndNegativeTime(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	ids := cpuStartAttempts(t, s, 1)
	if err := s.SetAttemptCPU(ctx, ids[0]+100, time.Second); !errors.Is(err, ErrNotFound) {
		t.Fatalf("SetAttemptCPU of a missing attempt = %v, want ErrNotFound", err)
	}
	if err := s.SetAttemptCPU(ctx, ids[0], -time.Second); err == nil {
		t.Fatal("SetAttemptCPU with a negative time succeeded, want an error")
	}
	if a := cpuAttempt(t, s, ids[0]); a.CPU != nil {
		t.Fatalf("CPU = %v after refused writes, want unknown", *a.CPU)
	}
}

func TestCPUTimeMigrationIsAdditiveAndOldRowsReadUnknown(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := cpuMigrationIndex(t)
	if !migrations[i].Additive {
		t.Fatalf("migration %d (cpu_ms) is not additive", i+1)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	ids := cpuStartAttempts(t, old, 1)
	_, oldMinReader := readMinReader(t, old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}

	// Migrate up to the cpu_ms migration only: a later migration that is not additive would
	// keep the older mill out for its own reason.
	s, err := openWith(ctx, path, migrations[:i+1])
	if err != nil {
		t.Fatal(err)
	}
	if v, err := s.SchemaVersion(ctx); err != nil || v != i+1 {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, i+1)
	}
	if _, minReader := readMinReader(t, s); minReader != oldMinReader {
		t.Fatalf("min_reader = %d, want %d (unchanged)", minReader, oldMinReader)
	}
	if a := cpuAttempt(t, s, ids[0]); a.CPU != nil {
		t.Fatalf("CPU = %v on a row from before the migration, want unknown", *a.CPU)
	}
	if err := s.SetAttemptCPU(ctx, ids[0], time.Second); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}

	// A mill from before the migration still opens the database and reads its attempts.
	older, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatalf("a mill at schema %d cannot open the migrated database: %v", i, err)
	}
	t.Cleanup(func() { older.Close() })
	if as, err := older.Attempts(ctx, "g1/t0"); err != nil || len(as) != 1 {
		t.Fatalf("older mill Attempts = %+v, %v; want one attempt", as, err)
	}
}
