package store

import (
	"context"
	"testing"
	"time"
)

// cqSetStatus sets the status of task id, as the pipeline would have moved it.
func cqSetStatus(t *testing.T, s *Store, id, status string) {
	t.Helper()
	if _, err := s.DB().Exec(`UPDATE tasks SET status = ? WHERE id = ?`, status, id); err != nil {
		t.Fatalf("set status of %s: %v", id, err)
	}
}

// cqClaimAs claims with filter f for c and fails the test on an error.
func cqClaimAs(t *testing.T, s *Store, c Claimer, f ClaimFilter) (Command, bool) {
	t.Helper()
	w, ok, err := s.ClaimCommand(context.Background(), c, kwcAt.Add(time.Hour), f)
	if err != nil {
		t.Fatalf("ClaimCommand(%s, %v): %v", c.Owner, f.Kinds, err)
	}
	return w, ok
}

func TestClaimCommandTakesTheGateOfAPublishedTaskBeforeAnOlderOne(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "impl", "pub")
	cqSetStatus(t, s, "impl", TaskRunning)
	cqSetStatus(t, s, "pub", TaskPublished)
	older, _ := kwQueue(t, s, CommandGate, "impl", kwcAt)
	newer, _ := kwQueue(t, s, CommandGate, "pub", kwcAt.Add(time.Minute))

	w, ok := cqClaimAs(t, s, kwcClaimer(101), ClaimAll())
	if !ok || w.ID != newer {
		t.Fatalf("claimed %+v, %v; want the published task's gate %d", w, ok, newer)
	}
	w, ok = cqClaimAs(t, s, kwcClaimer(102), ClaimAll())
	if !ok || w.ID != older {
		t.Fatalf("second claim = %+v, %v; want the running task's gate %d", w, ok, older)
	}
}

func TestClaimCommandTakesACommandWithPriorityBeforeAnOlderOne(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a", "b")
	older, _ := kwQueue(t, s, CommandCIFix, "a", kwcAt)
	urgent, _, err := s.QueueCommand(context.Background(), QueueSpec{Kind: CommandCIFix, TaskID: "b", Priority: 1}, kwcAt.Add(time.Minute))
	if err != nil {
		t.Fatal(err)
	}

	w, ok := cqClaimAs(t, s, kwcClaimer(101), ClaimAll())
	if !ok || w.ID != urgent {
		t.Fatalf("claimed %+v, %v; want the command with priority %d", w, ok, urgent)
	}
	w, ok = cqClaimAs(t, s, kwcClaimer(101), ClaimAll())
	if !ok || w.ID != older {
		t.Fatalf("second claim = %+v, %v; want the older command %d", w, ok, older)
	}
}

func TestClaimCommandSkipsATaskWithARunningCommandUntilItEnds(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	ctx := context.Background()
	c := kwcClaimer(101)
	first, _ := kwQueue(t, s, CommandCIFix, "a", kwcAt)
	w, ok := cqClaimAs(t, s, c, ClaimAll())
	if !ok || w.ID != first {
		t.Fatalf("claimed %+v, %v; want %d", w, ok, first)
	}
	// A gate command of the task is not held back by it (TestCommandClaimTakesTheGateCommandOfATaskWhoseCIFixRuns).
	second, _ := kwQueue(t, s, CommandRetryHeld, "a", kwcAt.Add(time.Minute))

	if w, ok := cqClaimAs(t, s, kwcClaimer(102), ClaimAll()); ok {
		t.Fatalf("claimed %+v while command %d of the same task runs; want nothing", w, first)
	}
	if w, ok := cqClaimAs(t, s, c, ClaimAll()); ok {
		t.Fatalf("the holder of %d claimed %+v of the same task; want nothing", first, w)
	}
	if err := s.FinishCommand(ctx, first, CommandDone, "fixed", "", kwcAt.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	w, ok = cqClaimAs(t, s, kwcClaimer(102), ClaimAll())
	if !ok || w.ID != second {
		t.Fatalf("claim after %d ended = %+v, %v; want %d", first, w, ok, second)
	}
}

func TestClaimCommandTakesOnlyTheKindsOfItsFilter(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a", "b")
	cqSetStatus(t, s, "a", TaskPublished)
	kwQueue(t, s, CommandGate, "a", kwcAt)
	if _, _, err := s.QueueCommand(context.Background(), QueueSpec{Kind: CommandGate, Key: "gate repo"}, kwcAt); err != nil {
		t.Fatal(err)
	}
	fix, _ := kwQueue(t, s, CommandCIFix, "b", kwcAt.Add(time.Minute))
	only := ClaimFilter{Kinds: []string{CommandCIFix}}

	w, ok := cqClaimAs(t, s, kwcClaimer(101), only)
	if !ok || w.ID != fix {
		t.Fatalf("claimed %+v, %v; want the ci-fix %d", w, ok, fix)
	}
	if w, ok := cqClaimAs(t, s, kwcClaimer(101), only); ok {
		t.Fatalf("claimed %+v with Kinds=[ci-fix]; want nothing, only gates are left", w)
	}
}

func TestClaimCommandQueuesAGateOfADeadHolderAgain(t *testing.T) {
	t.Parallel()
	s := claimStore(t, map[int]bool{4001: true}, "dead", "live")
	deadGate, _ := kwQueue(t, s, CommandGate, "dead", kwcAt)
	liveGate, _ := kwQueue(t, s, CommandGate, "live", kwcAt)
	kwStart(t, s, deadGate, "4001-aa-bb", kwcAt)
	kwStart(t, s, liveGate, "4002-aa-bb", kwcAt)
	c := Claimer{Owner: "4003-cc-dd", PID: 4003, Command: "run", Executable: "mill"}

	w, ok := cqClaimAs(t, s, c, ClaimAll())
	if !ok || w.ID != deadGate || w.Holder != c.Owner {
		t.Fatalf("claimed %+v, %v; want the dead holder's gate %d held by %s", w, ok, deadGate, c.Owner)
	}
	if state, holder := kwcState(t, s, liveGate); state != CommandRunning || holder != "4002-aa-bb" {
		t.Errorf("live holder's gate %d = %s/%s; want running/4002-aa-bb", liveGate, state, holder)
	}
	if w, ok := cqClaimAs(t, s, Claimer{Owner: "4004-cc-dd", PID: 4004, Command: "run"}, ClaimAll()); ok {
		t.Fatalf("second claim took %+v; want nothing, the requeued gate is claimed once", w)
	}
}

func TestClaimCommandOfAGateLeavesTaskClaimsUnchanged(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a", "b")
	ctx := context.Background()
	other := kwcClaimer(202)
	if err := s.ClaimTasks(ctx, other, []string{"b"}); err != nil {
		t.Fatal(err)
	}
	gate, _ := kwQueue(t, s, CommandGate, "b", kwcAt)
	kwQueue(t, s, CommandGate, "a", kwcAt.Add(time.Minute))
	c := kwcClaimer(101)

	w, ok := cqClaimAs(t, s, c, ClaimAll())
	if !ok || w.ID != gate || w.Holder != c.Owner {
		t.Fatalf("claimed %+v, %v; want gate %d held by %s", w, ok, gate, c.Owner)
	}
	if owner := kwcClaimOwner(t, s, "b"); owner != other.Owner {
		t.Errorf("claim on b owned by %q; want %q, untouched by the gate claim", owner, other.Owner)
	}
	if owner := kwcClaimOwner(t, s, "a"); owner != "" {
		t.Errorf("claim on a owned by %q; want none", owner)
	}
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM task_claims`).Scan(&n); err != nil || n != 1 {
		t.Errorf("task_claims has %d rows (%v); want only the claim on b", n, err)
	}
}
