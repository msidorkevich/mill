package store

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
)

// ruRecorded is the usage recorded while the attempt ran: $1.25 and 59,000 tokens.
var ruRecorded = budget.Usage{InputTokens: 50000, OutputTokens: 9000, CostUSD: 1.25}

// ruRunning creates task t1, starts its first implementer attempt, records ruRecorded on it
// and returns its id.
func ruRunning(t *testing.T, s *Store) int64 {
	t.Helper()
	ctx := context.Background()
	id := startMarkedTask(t, s)
	if err := s.UpdateAttemptUsage(ctx, id, ruRecorded, false); err != nil {
		t.Fatal(err)
	}
	return id
}

// ruAttempt returns the only attempt of task t1.
func ruAttempt(t *testing.T, s *Store) Attempt {
	t.Helper()
	got, err := s.Attempts(context.Background(), "t1")
	if err != nil || len(got) != 1 {
		t.Fatalf("Attempts = %+v, %v; want one attempt", got, err)
	}
	return got[0]
}

func TestRecoverInterruptedWithoutRecoveredUsageKeepsRecordedSpend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	ruRunning(t, s)
	if _, n, err := s.RecoverInterrupted(ctx, map[int64]AbandonedUsage{}); err != nil || n != 1 {
		t.Fatalf("RecoverInterrupted = %d, %v; want 1 attempt", n, err)
	}
	a := ruAttempt(t, s)
	if a.Status != AttemptAbandoned {
		t.Fatalf("status = %s, want %s", a.Status, AttemptAbandoned)
	}
	if a.Usage != ruRecorded || a.CostEstimated {
		t.Fatalf("usage = %+v estimated=%v; want %+v, not estimated", a.Usage, a.CostEstimated, ruRecorded)
	}
	tu, err := s.TaskUsage(ctx, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if tu.CostUSD != 1.25 || tu.Tokens(budget.CountAll) != 59000 {
		t.Fatalf("TaskUsage = %+v; want $1.25 and 59,000 tokens", tu)
	}
}

func TestRecoverInterruptedNeverLowersRecordedSpend(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := ruRunning(t, s)
	lower := budget.Usage{InputTokens: 1000, OutputTokens: 100, CostUSD: 0.10}
	if _, _, err := s.RecoverInterrupted(ctx, map[int64]AbandonedUsage{id: {Usage: lower, CostEstimated: true}}); err != nil {
		t.Fatal(err)
	}
	a := ruAttempt(t, s)
	if a.Usage != ruRecorded || a.CostEstimated {
		t.Fatalf("usage = %+v estimated=%v; want the recorded %+v, not estimated", a.Usage, a.CostEstimated, ruRecorded)
	}
}

func TestRecoverInterruptedRecordsHigherRecoveredUsage(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := ruRunning(t, s)
	higher := budget.Usage{InputTokens: 70000, OutputTokens: 12000, CostUSD: 2.5}
	if _, _, err := s.RecoverInterrupted(ctx, map[int64]AbandonedUsage{id: {Usage: higher, CostEstimated: true}}); err != nil {
		t.Fatal(err)
	}
	a := ruAttempt(t, s)
	if a.Usage != higher || !a.CostEstimated {
		t.Fatalf("usage = %+v estimated=%v; want %+v, estimated", a.Usage, a.CostEstimated, higher)
	}
}

func TestSetAttemptRunnerRoundTrips(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	id := startMarkedTask(t, s)
	if got := ruAttempt(t, s).Runner; got != "" {
		t.Fatalf("Runner = %q before SetAttemptRunner, want unknown", got)
	}
	if err := s.SetAttemptRunner(ctx, id, "codex"); err != nil {
		t.Fatal(err)
	}
	if got := ruAttempt(t, s).Runner; got != "codex" {
		t.Fatalf("Runner = %q, want codex", got)
	}
	if err := s.SetAttemptRunner(ctx, id+100, "codex"); err == nil {
		t.Fatal("SetAttemptRunner of an unknown attempt succeeded, want an error")
	}
}

func TestAttemptRunnerIsUnknownOnRowsOfAMigratedDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	// Schema 27 is the last one without the runner column.
	old, err := openWith(ctx, path, migrations[:27])
	if err != nil {
		t.Fatal(err)
	}
	startMarkedTask(t, old)
	_, oldMinReader := readMinReader(t, old)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	if v, err := s.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("SchemaVersion = %d, %v; want %d", v, err, LatestVersion)
	}
	if got := ruAttempt(t, s).Runner; got != "" {
		t.Fatalf("Runner = %q on an old row, want unknown", got)
	}
	if _, minReader := readMinReader(t, s); minReader != blockStateMinReaderAfter(oldMinReader) {
		t.Fatalf("min_reader = %d, want %d (unchanged: the migration is additive)", minReader, blockStateMinReaderAfter(oldMinReader))
	}
}
