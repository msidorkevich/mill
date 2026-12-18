package cli

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// TestLiveClaimTaskIsLeftAloneByRecovery checks that a run's crash recovery recovers only
// the interrupted task: a running task claimed by a live process (here a sleeper, judged
// by the real liveness check) keeps its status and running attempt, is not counted in the
// recovery line, and its worker is not killed.
func TestLiveClaimTaskIsLeftAloneByRecovery(t *testing.T) {
	t.Parallel()
	root, tf := taskRepo(t, passScript, 3)
	ctx := context.Background()
	s, err := store.Open(ctx, project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := taskspec.Load(tf)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.CreateTask(ctx, spec); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "hello", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "hello", 1, "implementer"); err != nil {
		t.Fatal(err)
	}

	sleeper, done := startSleeper(t)
	pid := sleeper.Process.Pid
	if err := s.CreateTask(ctx, taskspec.Spec{ID: "held", Title: "held", Kind: "implement"}); err != nil {
		t.Fatal(err)
	}
	if err := s.ClaimTasks(ctx, store.Claimer{Owner: "keep-" + strconv.Itoa(pid), PID: pid, Command: rcvSleepSeconds, Executable: "sleep"}, []string{"held"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "held", store.TaskRunning, store.PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	heldAttempt, err := s.StartAttempt(ctx, "held", 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.SetAttemptProcess(ctx, heldAttempt, pid, "sleep", "raw"); err != nil {
		t.Fatal(err)
	}
	s.Close()

	r := groupBRun(t, root, "task", "run", "--file", tf, "--retry")
	if r.code != ExitOK || !strings.Contains(r.stdout, "recovered 1 interrupted task(s) and 1 running attempt(s)") {
		t.Fatalf("task run: %+v", r)
	}
	if strings.Contains(r.stdout, "held") {
		t.Errorf("output mentions the live-claimed task:\n%s", r.stdout)
	}
	if st := taskStatuses(t, root, "held")["held"]; st != store.TaskRunning {
		t.Errorf("held = %s after recovery; want %s", st, store.TaskRunning)
	}
	s, err = store.Open(ctx, project.PathsAt(root).DB, store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	atts, err := s.Attempts(ctx, "held")
	if err != nil {
		t.Fatal(err)
	}
	if len(atts) != 1 || atts[0].Status != store.AttemptRunning {
		t.Errorf("held attempts = %+v; want one running", atts)
	}
	// Last, as it stops the worker: recovery, which has returned, did not kill it.
	rcvStopLeftAlone(t, sleeper, done, "the worker of the live-claimed task")
}
