package nowrun

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// grrRunning claims and starts the next command and returns it.
func grrRunning(t *testing.T, s *store.Store, at time.Time) store.Command {
	t.Helper()
	ctx := context.Background()
	h := store.Claimer{Owner: "h", PID: 1, Command: "run", Executable: "mill"}
	c, ok, err := s.ClaimCommand(ctx, h, at)
	if err != nil || !ok {
		t.Fatalf("claim: %v %v", ok, err)
	}
	if err := s.StartCommand(ctx, c.ID, h.Owner, at); err != nil {
		t.Fatal(err)
	}
	return c
}

func TestRowsRerunIsListedDirectlyAfterItsGate(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a")
	queue(t, s, store.CommandGate, "a")
	c := grrRunning(t, s, now.Add(-5*time.Minute))
	queue(t, s, store.CommandCIFix, "a")
	read := func() []string { return lines(rows(t, s, Options{QueuedWaits: noWaits})) }
	before := read()
	if len(before) != 2 || before[0] != "gate a  running 5m00s  holder h" {
		t.Fatalf("rows without a re-run = %q", before)
	}

	if err := s.SetCommandStep(ctx, c.ID, "h", "re-run of 22 failed tests", now.Add(-123*time.Second)); err != nil {
		t.Fatal(err)
	}
	want := []string{before[0], "re-run of 22 failed tests a  running 2m03s  holder h", before[1]}
	if got := read(); !slices.Equal(got, want) {
		t.Fatalf("rows = %q, want %q", got, want)
	}

	if err := s.SetCommandStep(ctx, c.ID, "h", "", now); err != nil {
		t.Fatal(err)
	}
	if got := read(); !slices.Equal(got, before) {
		t.Fatalf("rows after the re-run = %q, want %q", got, before)
	}
}
