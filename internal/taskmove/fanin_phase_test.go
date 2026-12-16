package taskmove

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

const tmsFanIn = "g1/c"

// tmsFanInSetup is a claimed task c that depends on a, which changes shared.txt, and b, which
// changes bFile.
func tmsFanInSetup(t *testing.T, bFile string) *tmsEnv {
	t.Helper()
	e := tmsSetup(t, runner.Script{}, []taskspec.Spec{tmsSpec("a"), tmsSpec("b"), tmsSpec("c", "a", "b")})
	e.wt = e.tmsBranch(t, tmsFanIn, "c.txt", "c\n")
	e.tmsBranch(t, "g1/a", "shared.txt", "a\n")
	e.tmsBranch(t, "g1/b", bFile, "b\n")
	if err := e.s.ClaimTasks(context.Background(), store.NewClaimer("test"), []string{tmsFanIn}); err != nil {
		t.Fatal(err)
	}
	return e
}

// tmsPhase reads the move phase of the fan-in task's claim from s.
func tmsPhase(t *testing.T, s *store.Store) string {
	t.Helper()
	claims, err := s.ClaimedTasks(context.Background())
	if err != nil {
		t.Error(err)
		return ""
	}
	c, ok := claims[tmsFanIn]
	if !ok {
		t.Errorf("%s holds no claim", tmsFanIn)
	}
	return c.MovePhase
}

func TestMoveFanInPhaseShowsWhileRestackingAndClears(t *testing.T) {
	t.Parallel()
	e := tmsFanInSetup(t, "b.txt")
	// The move records its result under the phase; read it then, as another process would.
	reader, err := store.Open(context.Background(), e.paths.DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { reader.Close() })
	var during []string
	e.onClock = func() { during = append(during, tmsPhase(t, reader)) }

	mr, err := e.tmsMove(t, tmsFanIn)
	e.onClock = nil
	if err != nil {
		t.Fatal(err)
	}
	want := store.MovePhaseRebasing(mr.Onto)
	if len(during) == 0 || slices.ContainsFunc(during, func(p string) bool { return p != want }) {
		t.Errorf("phases during the move = %q, want %q", during, want)
	}
	if got := tmsPhase(t, e.s); got != "" {
		t.Errorf("phase after Move = %q, want none", got)
	}
}

func TestMoveFanInPhaseIsClearedAfterConflict(t *testing.T) {
	t.Parallel()
	e := tmsFanInSetup(t, "shared.txt")
	e.rv = nil
	_, err := e.tmsMove(t, tmsFanIn)
	var ce *ConflictError
	if !errors.As(err, &ce) {
		t.Fatalf("Move = %v, want a conflict", err)
	}
	if got := tmsPhase(t, e.s); got != "" {
		t.Errorf("phase after Move = %q, want none", got)
	}
}
