//go:build e2e

package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// cqrDeadHolder is the owner of a claimer whose process (pid 2147483646, beyond any pid limit)
// is not alive.
const cqrDeadHolder = "2147483646-dead-holder"

// cqrQueue queues a gate command of task at its head whose check appends a line to counter.
func cqrQueue(t *testing.T, root string, s *store.Store, task, counter string) int64 {
	t.Helper()
	br, err := s.GetBranch(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	cmd := "echo ran >> " + testenv.Quote(counter)
	id, err := gatecmd.Queue(context.Background(), s, gatecmd.Input{Commit: br.HeadSHA, TaskID: task, Cmds: []string{cmd},
		Fingerprint: store.GateFingerprint(cmd, nil, nil, nil), Label: task, LogDir: t.TempDir(), Root: root}, 0, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// cqrStartRun starts `mill run` with a millisecond poll and an injected clock; the returned
// stop cancels it and waits for it to end.
func cqrStartRun(t *testing.T, root string) (r *asyncRun, stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	r = startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
			Now: func() time.Time { return now }}, []string{"run"})
	})
	stop = func() {
		cancel()
		runwCleanupReceive(t, "mill run to end", runwOutput(r.stdout, r.stderr), r.done)
	}
	t.Cleanup(stop)
	return r, stop
}

// cqrWaitState waits until every command of ids is in state.
func cqrWaitState(t *testing.T, s *store.Store, r *asyncRun, state string, ids ...int64) {
	t.Helper()
	runwEventuallyUntil(t, "the gate commands to be "+state, runwOutput(r.stdout, r.stderr), r.ended(), func() bool {
		for _, id := range ids {
			c, err := s.CommandByID(context.Background(), id)
			if err != nil {
				t.Fatal(err)
			}
			if c.State != state {
				return false
			}
		}
		return true
	})
}

// cqrRuns returns how many times the check appended to counter.
func cqrRuns(t *testing.T, counter string) int {
	t.Helper()
	b, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "ran\n")
}

func TestRunRestartLosesNoGateCommandAndRunsNoneTwice(t *testing.T) {
	g := newGates(t)
	root := schedRepoCfg(t, schedScript(map[string]string{"g1/a": "a.txt", "g1/b": "b.txt"}), loopE2EParallel)
	approvePlan(t, root, "g1", schedPlan(t, g, "Restart", schedTask{id: "a", file: "a.txt"}, schedTask{id: "b", file: "b.txt"}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	dir := t.TempDir()
	doneCounter := filepath.Join(dir, "done")
	deadCounter := filepath.Join(dir, "dead")
	queuedCounter := filepath.Join(dir, "queued")

	// Before the restart: one command runs to its end under the first run.
	doneID := cqrQueue(t, root, s, "g1/a", doneCounter)
	r1, stop1 := cqrStartRun(t, root)
	cqrWaitState(t, s, r1, store.CommandDone, doneID)
	stop1()
	if n := cqrRuns(t, doneCounter); n != 1 {
		t.Fatalf("done-before command ran %d times before the restart, want 1", n)
	}

	// The crash: a command claimed and started by a holder whose process is dead, and one queued.
	deadID := cqrQueue(t, root, s, "g1/a", deadCounter)
	dead := store.Claimer{Owner: cqrDeadHolder, PID: 2147483646, Command: "run", Executable: "mill"}
	c, ok, err := s.ClaimCommand(ctx, dead, time.Now(), store.ClaimFilter{Kinds: []string{store.CommandGate}})
	if err != nil || !ok || c.ID != deadID || c.State != store.CommandRunning {
		t.Fatalf("claim as the dead holder = %+v, %v, %v; want command %d running", c, ok, err, deadID)
	}
	queuedID := cqrQueue(t, root, s, "g1/b", queuedCounter)

	// The restart.
	r2, _ := cqrStartRun(t, root)
	cqrWaitState(t, s, r2, store.CommandDone, deadID, queuedID)

	// No row is lost or added: the three commands are all there, and no fourth exists.
	if _, err := s.CommandByID(ctx, queuedID+1); err == nil {
		t.Errorf("command %d exists after the restart; the restart added a row", queuedID+1)
	}
	for _, id := range []int64{doneID, deadID, queuedID} {
		cmd, err := s.CommandByID(ctx, id)
		if err != nil || cmd.State != store.CommandDone {
			t.Errorf("command %d = %+v, %v; want done", id, cmd, err)
		}
	}
	if n := cqrRuns(t, deadCounter); n != 1 {
		t.Errorf("requeued command's check ran %d times after the restart, want 1", n)
	}
	if n := cqrRuns(t, queuedCounter); n != 1 {
		t.Errorf("queued command's check ran %d times, want 1", n)
	}
	if n := cqrRuns(t, doneCounter); n != 1 {
		t.Errorf("command done before the restart ran %d times in total, want 1", n)
	}
}
