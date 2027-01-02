package store

import (
	"context"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

const (
	sarDead = "4001-aa-bb" // a holder whose process has died in the stores of sarStore
	sarLive = "4002-aa-bb"
)

var (
	sarAt   = kwcAt.Add(time.Hour) // when the dead holder's commands are settled
	sarNext = Claimer{Owner: "4003-cc-dd", PID: 4003, Command: "run", Executable: "mill"}
)

// sarStore opens a store with tasks ids in which the process of sarDead has died.
func sarStore(t *testing.T, ids ...string) *Store {
	t.Helper()
	return claimStore(t, map[int]bool{4001: true}, ids...)
}

// sarHeld queues a command of kind on task and claims it for holder, started or only claimed.
func sarHeld(t *testing.T, s *Store, kind, task, holder string, started bool) int64 {
	t.Helper()
	id, _ := kwQueue(t, s, kind, task, kwcAt)
	claim := s.ClaimCommandPending
	if started {
		claim = s.ClaimCommand
	}
	c := Claimer{Owner: holder, PID: 1, Command: "run", Executable: "mill"}
	w, ok, err := claim(context.Background(), c, kwcAt, ClaimFilter{Kinds: []string{kind}, IDs: []int64{id}})
	if err != nil || !ok || w.ID != id || w.StartedAt.IsZero() == started {
		t.Fatalf("claim of %s command %d for %s = %+v, %v, %v; want it, started %v", kind, id, holder, w, ok, err, started)
	}
	return id
}

// sarClaim claims a command of any kind for sarNext at sarAt.
func sarClaim(t *testing.T, s *Store) (Command, bool) {
	t.Helper()
	w, ok, err := s.ClaimCommand(context.Background(), sarNext, sarAt, ClaimFilter{Kinds: CommandKinds})
	if err != nil {
		t.Fatalf("ClaimCommand: %v", err)
	}
	return w, ok
}

func sarEnd(t *testing.T, s *Store) {
	t.Helper()
	if err := s.EndDeadAgents(context.Background(), sarAt); err != nil {
		t.Fatalf("EndDeadAgents: %v", err)
	}
}

func sarRead(t *testing.T, s *Store, id int64) Command {
	t.Helper()
	w, err := s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

// sarWantInterrupted fails the test unless command id ended at sarAt as interrupted.
func sarWantInterrupted(t *testing.T, s *Store, id int64) {
	t.Helper()
	if w := sarRead(t, s, id); w.State != CommandFailed || w.Outcome != "interrupted" || !w.EndedAt.Equal(sarAt) || w.Step != "" {
		t.Errorf("command %d = %+v; want failed as interrupted at %v with no step", id, w, sarAt)
	}
}

func TestDeadAgentStartedEndsAsInterruptedAtTheNextClaim(t *testing.T) {
	t.Parallel()
	s := sarStore(t, "a")
	id := sarHeld(t, s, CommandAgent, "a", sarDead, true)
	if err := s.SetCommandStep(context.Background(), id, sarDead, "working", kwcAt); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if w, ok := sarClaim(t, s); ok {
			t.Fatalf("claim took %+v; want nothing", w)
		}
		sarWantInterrupted(t, s, id)
	}
}

func TestDeadAgentStartedEndsAtAClaimOfOtherKinds(t *testing.T) {
	t.Parallel()
	s := sarStore(t, "a")
	id := sarHeld(t, s, CommandAgent, "a", sarDead, true)
	if w, ok := kwcClaim(t, s, sarNext, sarAt); ok {
		t.Fatalf("claim took %+v; want nothing", w)
	}
	sarWantInterrupted(t, s, id)
}

func TestDeadAgentOnlyClaimedIsTakenByTheNextClaim(t *testing.T) {
	t.Parallel()
	s := sarStore(t, "a")
	id := sarHeld(t, s, CommandAgent, "a", sarDead, false)
	w, ok := sarClaim(t, s)
	if !ok || w.ID != id || w.Holder != sarNext.Owner || !w.StartedAt.Equal(sarAt) {
		t.Fatalf("claim took %+v, %v; want command %d for %s", w, ok, id, sarNext.Owner)
	}
}

func TestDeadAgentEndDeadAgentsSplitsByStart(t *testing.T) {
	t.Parallel()
	s := sarStore(t, "started", "claimed")
	// Both are held before any is settled: queueing and claiming settle dead agents too.
	started := sarHeld(t, s, CommandAgent, "started", sarLive, true)
	claimed := sarHeld(t, s, CommandAgent, "claimed", sarLive, false)
	if _, err := s.DB().Exec(`UPDATE commands SET holder = ?`, sarDead); err != nil {
		t.Fatal(err)
	}

	sarEnd(t, s)
	sarWantInterrupted(t, s, started)
	if w := sarRead(t, s, claimed); w.State != CommandQueued || w.Holder != "" || !w.ClaimedAt.IsZero() || !w.EndedAt.IsZero() || w.Outcome != "" {
		t.Errorf("claimed command = %+v; want queued with no holder, claim, end or outcome", w)
	}
	if w, ok := sarClaim(t, s); !ok || w.ID != claimed {
		t.Errorf("claim took %+v, %v; want command %d", w, ok, claimed)
	}
}

func TestDeadAgentKeyIsQueuedAnew(t *testing.T) {
	t.Parallel()
	s := sarStore(t, "a")
	old := sarHeld(t, s, CommandAgent, "a", sarDead, true)
	id, queued := kwQueue(t, s, CommandAgent, "a", sarAt)
	if !queued || id == old {
		t.Fatalf("QueueCommand = %d, %v; want a new command, not %d", id, queued, old)
	}
	sarWantInterrupted(t, s, old)
	if w, ok := sarClaim(t, s); !ok || w.ID != id {
		t.Errorf("claim took %+v, %v; want the new command %d", w, ok, id)
	}
}

func TestDeadAgentSettlingLeavesLiveAndQueuedOnesUnchanged(t *testing.T) {
	t.Parallel()
	s := sarStore(t, "started", "claimed", "queued")
	ids := []int64{
		sarHeld(t, s, CommandAgent, "started", sarLive, true),
		sarHeld(t, s, CommandAgent, "claimed", sarLive, false),
	}
	queued, _ := kwQueue(t, s, CommandAgent, "queued", kwcAt)
	ids = append(ids, queued)
	var before []Command
	for _, id := range ids {
		before = append(before, sarRead(t, s, id))
	}
	check := func(when string) {
		t.Helper()
		for i, id := range ids {
			if w := sarRead(t, s, id); !reflect.DeepEqual(w, before[i]) {
				t.Errorf("command after %s = %+v; want unchanged %+v", when, w, before[i])
			}
		}
	}
	sarEnd(t, s)
	check("EndDeadAgents")
	if w, ok := kwcClaim(t, s, sarNext, sarAt); ok {
		t.Fatalf("claim took %+v; want nothing", w)
	}
	check("a claim")
	if id, added := kwQueue(t, s, CommandAgent, "started", sarAt); added || id != ids[0] {
		t.Errorf("QueueCommand of a live holder's key = %d, %v; want %d, false", id, added, ids[0])
	}
	check("queueing a live holder's key")
}

func TestDeadAgentRuleLeavesAStartedGateToBeQueuedAgain(t *testing.T) {
	t.Parallel()
	s := sarStore(t, "a")
	gate := sarHeld(t, s, CommandGate, "a", sarDead, true)
	sarEnd(t, s)
	if state, holder := kwcState(t, s, gate); state != CommandRunning || holder != sarDead {
		t.Errorf("gate after EndDeadAgents = %s/%s; want still running/%s", state, holder, sarDead)
	}
	if w, ok := kwcClaim(t, s, sarNext, sarAt); !ok || w.ID != gate || w.Holder != sarNext.Owner {
		t.Errorf("claim took %+v, %v; want the gate %d queued again and taken", w, ok, gate)
	}
}

// A command that changed between the read and the write transaction is left as it is.
func TestDeadAgentChangedSinceItWasReadIsLeftAlone(t *testing.T) {
	t.Parallel()
	for name, settle := range map[string]func(*testing.T, *Store){
		"EndDeadAgents": sarEnd,
		"claim": func(t *testing.T, s *Store) {
			if w, ok := kwcClaim(t, s, sarNext, sarAt); ok {
				t.Fatalf("claim took %+v; want nothing", w)
			}
		},
	} {
		for change, tc := range map[string]struct {
			started bool // whether the command was started when it was read
			apply   func(s *Store, id int64) error
		}{
			"finished": {true, func(s *Store, id int64) error {
				return s.FinishCommand(context.Background(), id, CommandDone, "ok", "", kwcAt)
			}},
			"started": {false, func(s *Store, id int64) error {
				return s.StartCommand(context.Background(), id, sarDead, kwcAt)
			}},
		} {
			t.Run(name+" "+change, func(t *testing.T) {
				t.Parallel()
				var s *Store
				var id int64
				var changed Command
				judged := false
				// The liveness check runs after the read, so it changes the command there.
				s, err := Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), Options{
					Now: func() time.Time { return fixed },
					ClaimAlive: func(c TaskClaim) (bool, error) {
						if judged {
							return false, nil
						}
						judged = true
						if err := tc.apply(s, id); err != nil {
							return false, err
						}
						changed = sarRead(t, s, id)
						return false, nil
					},
				})
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { s.Close() })
				if err := s.CreateTask(context.Background(), spec("a")); err != nil {
					t.Fatal(err)
				}
				id = sarHeld(t, s, CommandAgent, "a", sarDead, tc.started)

				settle(t, s)
				if !judged {
					t.Fatal("the holder's liveness was not judged")
				}
				if w := sarRead(t, s, id); !reflect.DeepEqual(w, changed) {
					t.Errorf("command = %+v; want it left as %+v", w, changed)
				}
			})
		}
	}
}

func TestDeadAgentOfAnotherRepositoryIsLeftAlone(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, map[int]bool{4001: true})
	id := sarHeld(t, st.b, CommandAgent, "b-run", sarDead, true)
	sarEnd(t, st.a)
	if state, holder := kwcState(t, st.b, id); state != CommandRunning || holder != sarDead {
		t.Errorf("command = %s/%s; want running/%s", state, holder, sarDead)
	}
	sarEnd(t, st.b)
	sarWantInterrupted(t, st.b, id)
}
