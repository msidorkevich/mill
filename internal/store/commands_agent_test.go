package store

import (
	"context"
	"strings"
	"testing"
	"time"
)

// sacAgents is the filter of a claim that takes agent commands only.
var sacAgents = ClaimFilter{Kinds: []string{CommandAgent}}

// sacQueue queues an agent command of key on task at at and fails the test on an error.
func sacQueue(t *testing.T, s *Store, task, key string, at time.Time) int64 {
	t.Helper()
	id, queued, err := s.QueueCommand(context.Background(), QueueSpec{Kind: CommandAgent, TaskID: task, Key: key}, at)
	if err != nil || !queued {
		t.Fatalf("QueueCommand(agent, %s, %s) = %d, %v, %v; want a new command", task, key, id, queued, err)
	}
	return id
}

// sacWantClaim claims with f for c and fails the test unless it takes command want (0 for none).
func sacWantClaim(t *testing.T, s *Store, c Claimer, f ClaimFilter, want int64) {
	t.Helper()
	w, ok := cqClaimAs(t, s, c, f)
	if ok != (want != 0) || w.ID != want {
		t.Fatalf("claim with %+v took %+v, %v; want command %d (0: none)", f, w, ok, want)
	}
}

func TestAgentCommandIsQueuedOncePerKey(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	id := sacQueue(t, s, "a", "agent a implement 1", kwcAt)
	w, err := s.CommandByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if w.Kind != CommandAgent || w.TaskID != "a" || w.State != CommandQueued {
		t.Errorf("queued command = %+v; want a queued agent command of a", w)
	}
	again, queued, err := s.QueueCommand(ctx, QueueSpec{Kind: CommandAgent, TaskID: "a", Key: "agent a implement 1"}, kwcAt.Add(time.Minute))
	if err != nil || queued || again != id {
		t.Errorf("second QueueCommand of the key = %d, %v, %v; want %d, false", again, queued, err, id)
	}
}

func TestAgentCommandWithoutATaskIsRefused(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	_, _, err := s.QueueCommand(ctx, QueueSpec{Kind: CommandAgent, Key: "agent repo"}, kwcAt)
	if err == nil || !strings.Contains(err.Error(), "task id is empty") {
		t.Errorf("QueueCommand(agent without a task) error = %v; want one saying the task id is empty", err)
	}
	if q, err := s.CommandQueue(ctx); err != nil || len(q) != 0 {
		t.Errorf("queue = %+v, %v; want empty", q, err)
	}
}

func TestAgentCommandRunsUnderTheTaskClaimOfAnotherOwner(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a")
	pipeline := kwcClaimer(202)
	if err := s.ClaimTasks(ctx, pipeline, []string{"a"}); err != nil {
		t.Fatal(err)
	}
	wantClaim := func(when string) {
		t.Helper()
		if owner := kwcClaimOwner(t, s, "a"); owner != pipeline.Owner {
			t.Fatalf("claim on a owned by %q %s; want %q", owner, when, pipeline.Owner)
		}
	}
	// The claimer that holds the task's claim may run the command itself.
	for _, c := range []Claimer{kwcClaimer(101), pipeline} {
		for name, end := range map[string]func(id int64) error{
			"finish":  func(id int64) error { return s.FinishCommand(ctx, id, CommandDone, "ok", "", kwcAt) },
			"skip":    func(id int64) error { return s.SkipCommand(ctx, id, "not wanted", kwcAt) },
			"requeue": func(id int64) error { return s.RequeueCommand(ctx, id) },
		} {
			id := sacQueue(t, s, "a", c.Owner+" "+name, kwcAt)
			only := ClaimFilter{Kinds: sacAgents.Kinds, IDs: []int64{id}}
			sacWantClaim(t, s, c, only, id)
			if state, holder := kwcState(t, s, id); state != CommandRunning || holder != c.Owner {
				t.Fatalf("command %d is %s under %q; want running under %q", id, state, holder, c.Owner)
			}
			wantClaim("while the agent command runs")
			if err := end(id); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			wantClaim("after " + name)
		}
	}
}

func TestAgentCommandOfADeadHolderIsQueuedAgain(t *testing.T) {
	t.Parallel()
	s := claimStore(t, map[int]bool{4001: true}, "dead", "live")
	dead := sacQueue(t, s, "dead", "", kwcAt)
	live := sacQueue(t, s, "live", "", kwcAt)
	// The dead holder only claimed its command: one it had started would end as interrupted.
	only := ClaimFilter{Kinds: sacAgents.Kinds, IDs: []int64{dead}}
	w, ok, err := s.ClaimCommandPending(context.Background(), Claimer{Owner: "4001-aa-bb", PID: 4001, Command: "run"}, kwcAt, only)
	if err != nil || !ok || w.ID != dead || !w.StartedAt.IsZero() {
		t.Fatalf("ClaimCommandPending = %+v, %v, %v; want command %d, not started", w, ok, err, dead)
	}
	kwStart(t, s, live, "4002-aa-bb", kwcAt)

	sacWantClaim(t, s, Claimer{Owner: "4003-cc-dd", PID: 4003, Command: "run"}, sacAgents, dead)
	if state, holder := kwcState(t, s, live); state != CommandRunning || holder != "4002-aa-bb" {
		t.Errorf("live holder's command = %s/%s; want running/4002-aa-bb", state, holder)
	}
}

func TestAgentCommandWaitsForARunningAgentOrGateOfItsTask(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{CommandAgent, CommandGate} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			s := claimStore(t, nil, "a", "b")
			c := kwcClaimer(101)
			first, _ := kwQueue(t, s, kind, "a", kwcAt)
			sacWantClaim(t, s, c, ClaimFilter{Kinds: []string{kind}}, first)
			second := sacQueue(t, s, "a", "second", kwcAt.Add(time.Minute))
			other := sacQueue(t, s, "b", "other", kwcAt.Add(2*time.Minute))

			sacWantClaim(t, s, c, sacAgents, other) // another task's command is not held back
			sacWantClaim(t, s, c, sacAgents, 0)
			if err := s.FinishCommand(context.Background(), first, CommandDone, "ok", "", kwcAt); err != nil {
				t.Fatal(err)
			}
			sacWantClaim(t, s, c, sacAgents, second)
		})
	}
}

func TestAgentCommandRunsWhileACommandThatMayHaveQueuedItRuns(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{CommandCIFix, CommandRetryHeld} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			s := claimStore(t, nil, "a")
			c := kwcClaimer(101)
			parent, _ := kwQueue(t, s, kind, "a", kwcAt)
			sacWantClaim(t, s, c, ClaimAll(), parent)
			agent := sacQueue(t, s, "a", "", kwcAt.Add(time.Minute))

			sacWantClaim(t, s, kwcClaimer(102), sacAgents, agent)
			if state, holder := kwcState(t, s, parent); state != CommandRunning || holder != c.Owner {
				t.Errorf("%s command is %s under %q; want still running under %q", kind, state, holder, c.Owner)
			}
		})
	}
}

func TestAgentCommandIsTakenOnlyByAFilterThatNamesIt(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	c := kwcClaimer(101)
	id := sacQueue(t, s, "a", "", kwcAt)

	if w, ok := kwcClaim(t, s, c, kwcAt); ok {
		t.Fatalf("claim without a filter took %+v; want nothing", w)
	}
	sacWantClaim(t, s, c, ClaimAll(), 0)
	sacWantClaim(t, s, c, ClaimFilter{IDs: []int64{id}}, 0)
	sacWantClaim(t, s, c, sacAgents, id)
}

func TestAgentCommandClaimWithIDsTakesOnlyAListedOneInQueueOrder(t *testing.T) {
	t.Parallel()
	for _, status := range []string{TaskVerified, TaskPublished} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := claimStore(t, nil, "unlisted", "pending", "ahead")
			cqSetStatus(t, s, "ahead", status)
			unlisted := sacQueue(t, s, "unlisted", "", kwcAt)
			pending := sacQueue(t, s, "pending", "", kwcAt.Add(time.Minute))
			ahead := sacQueue(t, s, "ahead", "", kwcAt.Add(2*time.Minute))
			c := kwcClaimer(101)
			listed := ClaimFilter{Kinds: sacAgents.Kinds, IDs: []int64{pending, ahead}}

			sacWantClaim(t, s, c, ClaimFilter{Kinds: sacAgents.Kinds, IDs: []int64{}}, 0)
			sacWantClaim(t, s, c, listed, ahead)
			sacWantClaim(t, s, c, listed, pending)
			sacWantClaim(t, s, c, listed, 0)
			if state, _ := kwcState(t, s, unlisted); state != CommandQueued {
				t.Errorf("unlisted command is %s; want queued", state)
			}
		})
	}
}

func TestAgentCommandSkipQueuedEndsTheOtherQueuedOnesOfTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := claimStore(t, nil, "a", "b")
	c := kwcClaimer(101)
	running := sacQueue(t, s, "a", "running", kwcAt)
	sacWantClaim(t, s, c, sacAgents, running)
	old1 := sacQueue(t, s, "a", "old 1", kwcAt)
	old2 := sacQueue(t, s, "a", "old 2", kwcAt)
	keep := sacQueue(t, s, "a", "keep", kwcAt)
	otherTask := sacQueue(t, s, "b", "", kwcAt)
	gate, _ := kwQueue(t, s, CommandGate, "a", kwcAt)
	before, err := s.CommandByID(ctx, running)
	if err != nil {
		t.Fatal(err)
	}
	at := kwcAt.Add(time.Hour)

	if n, err := s.SkipQueuedAgents(ctx, "a", keep, "superseded", at); err != nil || n != 2 {
		t.Fatalf("SkipQueuedAgents = %d, %v; want 2", n, err)
	}
	for _, id := range []int64{old1, old2} {
		w, err := s.CommandByID(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if w.State != CommandSkipped || w.Outcome != "superseded" || !w.EndedAt.Equal(at) {
			t.Errorf("command %d = %+v; want skipped as superseded at %v", id, w, at)
		}
	}
	for _, id := range []int64{keep, otherTask, gate} {
		if state, _ := kwcState(t, s, id); state != CommandQueued {
			t.Errorf("command %d is %s; want still queued", id, state)
		}
	}
	after, err := s.CommandByID(ctx, running)
	if err != nil {
		t.Fatal(err)
	}
	if after.State != CommandRunning || after.Holder != before.Holder || after.Outcome != "" || !after.EndedAt.IsZero() {
		t.Errorf("running command = %+v; want it unchanged from %+v", after, before)
	}

	// Without an exception the kept one ends too.
	if n, err := s.SkipQueuedAgents(ctx, "a", 0, "task ended", at); err != nil || n != 1 {
		t.Fatalf("SkipQueuedAgents without an exception = %d, %v; want 1", n, err)
	}
	if state, _ := kwcState(t, s, keep); state != CommandSkipped {
		t.Errorf("command %d is %s; want skipped", keep, state)
	}
	if _, err := s.SkipQueuedAgents(ctx, "", 0, "r", at); err == nil {
		t.Error("SkipQueuedAgents without a task id succeeded; want an error")
	}
}

func TestAgentCommandSkipQueuedLeavesAnotherRepositoryAlone(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	id := sacQueue(t, st.b, "b-run", "", kwcAt)
	if n, err := st.a.SkipQueuedAgents(context.Background(), "b-run", 0, "r", kwcAt); err != nil || n != 0 {
		t.Errorf("SkipQueuedAgents from another repository = %d, %v; want 0", n, err)
	}
	if state, _ := kwcState(t, st.b, id); state != CommandQueued {
		t.Errorf("command is %s; want still queued", state)
	}
}
