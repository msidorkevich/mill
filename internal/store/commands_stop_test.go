package store

import (
	"context"
	"testing"
	"time"
)

// stopRead returns command id as s reads it.
func stopRead(t *testing.T, s *Store, id int64) Command {
	t.Helper()
	w, err := s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestStopCommandEndsAQueuedOrRunningCommandAsSkipped(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	queued, _ := kwQueue(t, st.a, CommandRetryHeld, "a-run", fixed)
	running, _ := kwQueue(t, st.a, CommandCIFix, "a-rev", fixed)
	kwStart(t, st.a, running, "worker", fixed)
	if err := st.a.SetCommandStep(ctx, running, "worker", "testing", fixed); err != nil {
		t.Fatal(err)
	}
	end := fixed.Add(time.Minute)
	for _, id := range []int64{queued, running} {
		ok, err := st.a.StopCommand(ctx, id, "no longer wanted", end)
		if err != nil || !ok {
			t.Fatalf("StopCommand(%d) = %v, %v, want true", id, ok, err)
		}
		w := stopRead(t, st.a, id)
		if w.State != CommandSkipped || w.Outcome != "no longer wanted" || !w.EndedAt.Equal(end) {
			t.Errorf("command %d = %+v, want skipped with the reason and end time", id, w)
		}
		if w.Step != "" || !w.StepSince.IsZero() {
			t.Errorf("command %d step = %q since %v, want none", id, w.Step, w.StepSince)
		}
	}
}

func TestStopCommandLeavesAnEndedCommandUnchanged(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	for _, state := range []string{CommandDone, CommandFailed, CommandSkipped} {
		id, _ := kwQueue(t, st.a, CommandCIFix, "a-run", fixed)
		kwStart(t, st.a, id, "worker", fixed)
		var err error
		if state == CommandSkipped {
			err = st.a.SkipCommand(ctx, id, "first", fixed)
		} else {
			err = st.a.FinishCommand(ctx, id, state, "first", "", fixed)
		}
		if err != nil {
			t.Fatal(err)
		}
		before := stopRead(t, st.a, id)
		ok, err := st.a.StopCommand(ctx, id, "second", fixed.Add(time.Minute))
		if err != nil || ok {
			t.Errorf("StopCommand(%s) = %v, %v, want false", state, ok, err)
		}
		if after := stopRead(t, st.a, id); after.State != state || after.Outcome != "first" || !after.EndedAt.Equal(before.EndedAt) {
			t.Errorf("%s command changed to %+v", state, after)
		}
	}
}

func TestStopCommandLeavesACommandOfAnotherRepository(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.b, CommandCIFix, "b-run", fixed)
	ok, err := st.a.StopCommand(context.Background(), id, "not ours", fixed)
	if err != nil || ok {
		t.Errorf("StopCommand = %v, %v, want false", ok, err)
	}
	if w := stopRead(t, st.b, id); w.State != CommandQueued {
		t.Errorf("state = %s, want queued", w.State)
	}
}

func TestStopCommandLetsTheSameKeyBeQueuedAgain(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.a, CommandCIFix, "a-run", fixed)
	kwStart(t, st.a, id, "worker", fixed)
	if ok, err := st.a.StopCommand(context.Background(), id, "stopped", fixed); err != nil || !ok {
		t.Fatalf("StopCommand = %v, %v, want true", ok, err)
	}
	next, queued := kwQueue(t, st.a, CommandCIFix, "a-run", fixed)
	if !queued || next == id {
		t.Errorf("QueueCommand = %d, %v, want a new command", next, queued)
	}
}

func TestStopCommandMakesALaterFinishFail(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.a, CommandCIFix, "a-run", fixed)
	kwStart(t, st.a, id, "worker", fixed)
	if ok, err := st.a.StopCommand(ctx, id, "stopped", fixed); err != nil || !ok {
		t.Fatalf("StopCommand = %v, %v, want true", ok, err)
	}
	if err := st.a.FinishCommand(ctx, id, CommandDone, "ok", "", fixed); err == nil {
		t.Error("FinishCommand on a stopped command succeeded")
	}
	if w := stopRead(t, st.a, id); w.State != CommandSkipped || w.Outcome != "stopped" {
		t.Errorf("command = %+v, want it still skipped with its reason", w)
	}
}
