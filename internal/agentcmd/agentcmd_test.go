package agentcmd

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

var (
	testAt = time.Unix(1_000_000, 0).UTC()
	input  = Input{Task: "g1/a", Attempt: 2, Role: "implementer"}
	done   = End{State: store.CommandDone, Outcome: "verified", ResultRef: "g1/a/2/result.json"}
)

// setup returns the Deps of a temporary store holding task g1/a.
func setup(t *testing.T) Deps {
	t.Helper()
	ctx := context.Background()
	now := func() time.Time { return testAt }
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: now})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "agent", Tasks: []taskspec.Spec{{ID: "a", Title: "Task a", Kind: "implement", Spec: "change a",
		Acceptance: []string{"a changes"}, Owns: []string{}, Size: "S"}}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := s.CreateGoal(ctx, "agent", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	return Deps{Store: s, Now: now, Poll: time.Millisecond}
}

// queueInput queues the command of in as an earlier process would have and returns its id.
func queueInput(t *testing.T, d Deps, in Input) int64 {
	t.Helper()
	raw, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	id, queued, err := d.Store.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandAgent, TaskID: in.Task, Key: Key(in), Input: raw}, testAt)
	if err != nil || !queued {
		t.Fatalf("QueueCommand(%s) = %d, %v, %v; want a new command", Key(in), id, queued, err)
	}
	return id
}

func command(t *testing.T, d Deps, id int64) store.Command {
	t.Helper()
	c, err := d.Store.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// active returns the only queued or running command.
func active(t *testing.T, d Deps) store.Command {
	t.Helper()
	q, err := d.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 {
		t.Fatalf("queue = %+v; want one command", q)
	}
	return q[0]
}

func wantEnd(t *testing.T, c store.Command, state, outcome, ref string) {
	t.Helper()
	if c.State != state || c.Outcome != outcome || c.ResultRef != ref {
		t.Errorf("command %d = %s, outcome %q, result %q; want %s, %q, %q", c.ID, c.State, c.Outcome, c.ResultRef, state, outcome, ref)
	}
}

func TestAgentRunQueuesTheAttemptAndEndsItWithItsEnd(t *testing.T) {
	t.Parallel()
	d := setup(t)
	var during store.Command
	err := Run(context.Background(), d, input, 3, "first try", Job{Run: func(context.Context) (End, error) {
		during = active(t, d)
		return done, nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if during.Kind != store.CommandAgent || during.TaskID != input.Task || during.Key != "agent g1/a a2 implementer" ||
		during.Priority != 3 || during.Reason != "first try" || during.State != store.CommandRunning || during.StartedAt.IsZero() {
		t.Errorf("command during the attempt = %+v; want a started agent command of %+v", during, input)
	}
	if got, want := string(during.Input), `{"task":"g1/a","attempt":2,"role":"implementer"}`; got != want {
		t.Errorf("input = %s; want %s", got, want)
	}
	if in, err := ParseInput(during); err != nil || in != input {
		t.Errorf("ParseInput = %+v, %v; want %+v", in, err, input)
	}
	wantEnd(t, command(t, d, during.ID), store.CommandDone, done.Outcome, done.ResultRef)
}

func TestAgentRunParseInputRefusesAnotherCommand(t *testing.T) {
	t.Parallel()
	for name, c := range map[string]store.Command{
		"another kind": {Kind: store.CommandGate, Input: json.RawMessage(`{"task":"g1/a","attempt":1,"role":"r"}`)},
		"not JSON":     {Kind: store.CommandAgent, Input: json.RawMessage(`{`)},
		"no task":      {Kind: store.CommandAgent, Input: json.RawMessage(`{}`)},
	} {
		if in, err := ParseInput(c); err == nil {
			t.Errorf("%s: ParseInput = %+v; want an error", name, in)
		}
	}
}

func TestAgentRunWaitsInTheQueueUntilCheckLetsItStart(t *testing.T) {
	t.Parallel()
	d := setup(t)
	checks := 0
	ran := false
	err := Run(context.Background(), d, input, 0, "", Job{
		Check: func(context.Context) (string, error) {
			checks++
			if c := active(t, d); c.State != store.CommandQueued || ran {
				t.Errorf("check %d: command is %s, ran %v; want queued and not run", checks, c.State, ran)
			}
			if checks < 4 {
				return "no free slot", nil
			}
			return "", nil
		},
		Run: func(context.Context) (End, error) {
			ran = true
			if checks != 4 {
				t.Errorf("the attempt started after %d checks; want 4", checks)
			}
			return done, nil
		},
	})
	if err != nil || !ran {
		t.Fatalf("Run = %v, ran %v; want the attempt run", err, ran)
	}
}

func TestAgentRunNotReadyQueuesTheCommandAgain(t *testing.T) {
	t.Parallel()
	d := setup(t)
	id := queueInput(t, d, input)
	checks, runs := 0, 0
	err := Run(context.Background(), d, input, 0, "", Job{
		Check: func(context.Context) (string, error) {
			checks++
			if c := command(t, d, id); c.State != store.CommandQueued || c.Holder != "" || !c.StartedAt.IsZero() {
				t.Errorf("check %d: command = %+v; want it queued and unstarted", checks, c)
			}
			return "", nil
		},
		Run: func(context.Context) (End, error) {
			if runs++; runs == 1 {
				return End{}, ErrNotReady
			}
			return done, nil
		},
	})
	if err != nil || runs != 2 || checks != 2 {
		t.Fatalf("Run = %v after %d runs and %d checks; want nil after 2 and 2", err, runs, checks)
	}
	wantEnd(t, command(t, d, id), store.CommandDone, done.Outcome, done.ResultRef)
}

func TestAgentRunEndsFailedWithTheErrorOfTheAttempt(t *testing.T) {
	t.Parallel()
	d := setup(t)
	id := queueInput(t, d, input)
	boom := errors.New("worktree is gone")
	err := Run(context.Background(), d, input, 0, "", Job{Run: func(context.Context) (End, error) { return End{}, boom }})
	if !errors.Is(err, boom) {
		t.Errorf("Run = %v; want %v", err, boom)
	}
	wantEnd(t, command(t, d, id), store.CommandFailed, boom.Error(), "")
}

func TestAgentRunWithoutAnEndStateFails(t *testing.T) {
	t.Parallel()
	d := setup(t)
	id := queueInput(t, d, input)
	if err := Run(context.Background(), d, input, 0, "", Job{Run: func(context.Context) (End, error) { return End{}, nil }}); err == nil {
		t.Error("Run = nil; want an error for an End without a state")
	}
	if c := command(t, d, id); c.State != store.CommandFailed {
		t.Errorf("command is %s; want failed", c.State)
	}
}

func TestAgentRunStaysQueuedWhenTheContextEndsBeforeTheStart(t *testing.T) {
	t.Parallel()
	for name, wait := range map[string]string{"while it waits": "no free slot", "as it may start": ""} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := setup(t)
			id := queueInput(t, d, input)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			err := Run(ctx, d, input, 0, "", Job{
				Check: func(context.Context) (string, error) { cancel(); return wait, nil },
				Run:   func(context.Context) (End, error) { t.Error("the attempt ran"); return done, nil },
			})
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Run = %v; want context.Canceled", err)
			}
			if c := command(t, d, id); c.State != store.CommandQueued {
				t.Errorf("command is %s; want queued", c.State)
			}
		})
	}
}

func TestAgentRunIsInterruptedWhenTheContextEndsDuringTheAttempt(t *testing.T) {
	t.Parallel()
	d := setup(t)
	id := queueInput(t, d, input)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started, returned := make(chan struct{}), make(chan struct{})
	var err error
	go func() {
		defer close(returned)
		err = Run(ctx, d, input, 0, "", Job{Run: func(ctx context.Context) (End, error) {
			close(started)
			<-ctx.Done()
			return End{}, errors.New("the agent was killed")
		}})
	}()
	testenv.ReceiveUntil(t, "the attempt to start", started, testenv.End{What: "Run returned", C: returned})
	cancel()
	testenv.Receive(t, "Run to return", returned)
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v; want context.Canceled", err)
	}
	wantEnd(t, command(t, d, id), store.CommandFailed, "interrupted", "")
}

func TestAgentRunJoinsItsCommandOfADeadProcessAndSkipsOtherAttempts(t *testing.T) {
	t.Parallel()
	for name, claim := range map[string]func(*store.Store, context.Context, store.Claimer, time.Time, ...store.ClaimFilter) (store.Command, bool, error){
		"left queued":  nil,
		"left claimed": (*store.Store).ClaimCommandPending,
		"left running": (*store.Store).ClaimCommand,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			d := setup(t)
			ctx := context.Background()
			same := queueInput(t, d, input)
			// Queued before the claim: queueing an agent command settles those of dead processes,
			// which is left to Run here.
			other := queueInput(t, d, Input{Task: input.Task, Attempt: 1, Role: input.Role})
			if claim != nil {
				// An owner with pid 0 counts as a dead process.
				_, ok, err := claim(d.Store, ctx, store.Claimer{Owner: "0-aa-bb", Command: "run"}, testAt,
					store.ClaimFilter{Kinds: []string{store.CommandAgent}, IDs: []int64{same}})
				if err != nil || !ok {
					t.Fatalf("claim = %v, %v; want the command", ok, err)
				}
			}
			// A started attempt of a dead process is never run again: a new command takes its place.
			restarted := name == "left running"
			runs := 0
			var ran int64
			if err := Run(ctx, d, input, 0, "", Job{Run: func(context.Context) (End, error) {
				runs++
				wantEnd(t, command(t, d, other), store.CommandSkipped, "superseded", "")
				ran = active(t, d).ID
				return done, nil
			}}); err != nil {
				t.Fatal(err)
			}
			if runs != 1 {
				t.Errorf("the attempt ran %d times; want once", runs)
			}
			if (ran != same) != restarted {
				t.Errorf("command %d ran, the dead process left %d; want a new command: %v", ran, same, restarted)
			}
			if restarted {
				wantEnd(t, command(t, d, same), store.CommandFailed, store.AgentInterrupted, "")
			}
			wantEnd(t, command(t, d, ran), store.CommandDone, done.Outcome, done.ResultRef)
		})
	}
}

func TestAgentRunQueuesANewCommandWhenADeadProcessHadStartedIts(t *testing.T) {
	t.Parallel()
	d := setup(t)
	ctx := context.Background()
	old := queueInput(t, d, input)
	// An owner with pid 0 counts as a dead process.
	_, ok, err := d.Store.ClaimCommand(ctx, store.Claimer{Owner: "0-aa-bb", Command: "run"}, testAt, store.ClaimFilter{Kinds: []string{store.CommandAgent}})
	if err != nil || !ok {
		t.Fatalf("claim = %v, %v; want the command", ok, err)
	}
	var id int64
	if err := Run(ctx, d, input, 0, "", Job{Run: func(context.Context) (End, error) {
		id = active(t, d).ID
		return done, nil
	}}); err != nil {
		t.Fatal(err)
	}
	if id == old {
		t.Fatalf("command %d ran again; want a new command", old)
	}
	wantEnd(t, command(t, d, old), store.CommandFailed, Interrupted, "")
	wantEnd(t, command(t, d, id), store.CommandDone, done.Outcome, done.ResultRef)
}

func TestAgentRunFailsWhenItsCommandIsSupersededWhileItWaits(t *testing.T) {
	t.Parallel()
	d := setup(t)
	id := queueInput(t, d, input)
	err := Run(context.Background(), d, input, 0, "", Job{
		Check: func(ctx context.Context) (string, error) {
			_, err := d.Store.SkipQueuedAgents(ctx, input.Task, 0, "superseded", testAt)
			return "no free slot", err
		},
		Run: func(context.Context) (End, error) { t.Error("the attempt ran"); return done, nil },
	})
	if err == nil || !strings.Contains(err.Error(), "superseded") {
		t.Errorf("Run = %v; want an error saying it was superseded", err)
	}
	wantEnd(t, command(t, d, id), store.CommandSkipped, "superseded", "")
}

func TestAgentRunFailsWhenALiveProcessRunsItsCommand(t *testing.T) {
	t.Parallel()
	d := setup(t)
	id := queueInput(t, d, input)
	holder := store.NewClaimer("test")
	if _, ok, err := d.Store.ClaimCommand(context.Background(), holder, testAt, store.ClaimFilter{Kinds: []string{store.CommandAgent}}); err != nil || !ok {
		t.Fatalf("claim = %v, %v; want the command", ok, err)
	}
	ran := false
	err := Run(context.Background(), d, input, 0, "", Job{Run: func(context.Context) (End, error) { ran = true; return done, nil }})
	if err == nil || ran {
		t.Errorf("Run = %v, ran %v; want an error and no second run", err, ran)
	}
	if c := command(t, d, id); c.State != store.CommandRunning || c.Holder != holder.Owner {
		t.Errorf("command = %s held by %q; want it left running for %q", c.State, c.Holder, holder.Owner)
	}
}
