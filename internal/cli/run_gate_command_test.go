package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rwgRepo makes a repository whose task g1/a is verified, and returns it with its store.
func rwgRepo(t *testing.T) (string, *store.Store) {
	t.Helper()
	g := newGates(t)
	root := schedRepoCfg(t, `{"tasks": {"g1/a": `+taskSteps(`{"a.txt": "x\n"}`)+`}}`, loopE2EParallel)
	approvePlan(t, root, "g1", schedPlan(t, g, "Gate command", schedTask{id: "a", file: "a.txt"}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	s := openTestStore(t, root)
	if st, _ := statusOf(t, s, "g1/a"); st != store.TaskVerified {
		t.Fatalf("g1/a = %s, want verified", st)
	}
	return root, s
}

// rwgQueue queues a gate command of g1/a at commit (its head when ""), whose check appends a
// line to counter, and returns its id.
func rwgQueue(t *testing.T, root string, s *store.Store, commit, counter string) int64 {
	t.Helper()
	ctx := context.Background()
	if commit == "" {
		br, err := s.GetBranch(ctx, "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		commit = br.HeadSHA
	}
	cmd := "echo ran >> " + testenv.Quote(counter)
	id, err := gatecmd.Queue(ctx, s, gatecmd.Input{Commit: commit, TaskID: "g1/a", Cmds: []string{cmd},
		Fingerprint: store.GateFingerprint(cmd, nil, nil, nil), Label: "g1/a", LogDir: t.TempDir(), Root: root}, 0, "test", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// rwgStartRun starts `mill run`; at cleanup it is cancelled and waited for.
func rwgStartRun(t *testing.T, root string) *asyncRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}, []string{"run"})
	})
	t.Cleanup(func() {
		cancel()
		runwCleanupReceive(t, "mill run to end", runwOutput(r.stdout, r.stderr), r.done)
	})
	return r
}

// rwgWaitEnded waits until command id has ended and returns it.
func rwgWaitEnded(t *testing.T, s *store.Store, r *asyncRun, id int64) store.Command {
	t.Helper()
	var c store.Command
	runwEventuallyUntil(t, "the gate command to end", runwOutput(r.stdout, r.stderr), r.ended(), func() bool {
		var err error
		if c, err = s.CommandByID(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		return c.State != store.CommandQueued && c.State != store.CommandRunning
	})
	return c
}

func TestRunRunsQueuedGateCommand(t *testing.T) {
	root, s := rwgRepo(t)
	counter := filepath.Join(t.TempDir(), "counter")
	id := rwgQueue(t, root, s, "", counter)
	r := rwgStartRun(t, root)
	c := rwgWaitEnded(t, s, r, id)
	if c.State != store.CommandDone || c.ResultRef == "" {
		t.Fatalf("gate command = %+v, want done with a result_ref\n%s", c, r.stdout)
	}
	if _, err := os.Stat(c.ResultRef); err != nil {
		t.Errorf("result file: %v", err)
	}
	br, err := s.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	tree, err := gitx.TreeOf(context.Background(), root, br.HeadSHA)
	if err != nil {
		t.Fatal(err)
	}
	var in gatecmd.Input
	if err := json.Unmarshal(c.Input, &in); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.PassedGate(context.Background(), tree, in.Fingerprint); err != nil || !ok {
		t.Errorf("gate_results has no pass of tree %s: %v, %v", tree, ok, err)
	}
	b, err := os.ReadFile(counter)
	if err != nil || strings.Count(string(b), "ran\n") != 1 {
		t.Errorf("check_cmd counter = %q, %v; want one run", b, err)
	}
}

func TestRunSkipsGateOfMovedHead(t *testing.T) {
	root, s := rwgRepo(t)
	counter := filepath.Join(t.TempDir(), "counter")
	br, err := s.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	old, err := gitx.RevParse(context.Background(), root, br.HeadSHA+"~1")
	if err != nil {
		t.Fatal(err)
	}
	id := rwgQueue(t, root, s, old, counter)
	r := rwgStartRun(t, root)
	c := rwgWaitEnded(t, s, r, id)
	if c.State != store.CommandSkipped || !strings.Contains(c.Outcome, "no longer the head") {
		t.Fatalf("gate command = %+v, want skipped, no longer the head", c)
	}
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Errorf("check_cmd ran for a moved head (stat: %v)", err)
	}
	// The scheduler records the event after the command's end.
	runwEventuallyUntil(t, "the command-ended event", runwOutput(r.stdout, r.stderr), r.ended(), func() bool {
		evs, err := s.Events(context.Background(), 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range evs {
			if e.Kind == "command-ended" && strings.Contains(string(e.Data), `"status":"skipped"`) && strings.Contains(string(e.Data), "no longer the head") {
				return true
			}
		}
		return false
	})
}

func TestKeepWatchLeavesGateCommandQueued(t *testing.T) {
	root, s := rwgRepo(t)
	counter := filepath.Join(t.TempDir(), "counter")
	id := rwgQueue(t, root, s, "", counter)
	// A retry-held item is queued behind it, so the worker's claim passing over the gate
	// command is proved by that item running.
	if _, queued, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: store.CommandRetryHeld, TaskID: "g1/a", Reason: "retry requested"}, time.Now()); err != nil || !queued {
		t.Fatalf("queue retry-held: %v, %v", queued, err)
	}
	var out bytes.Buffer
	env := Env{Stdout: &out, Stderr: &out}
	w := &runCommand{env: env, who: "keep", s: s, claimer: keeperWorkClaimer("keep"), now: time.Now,
		opts: func() keeper.Options { return keeper.Options{} }}
	slots := scheduler.NewAgentSlots(2)
	for i := 0; i < 2; i++ {
		if _, err := drainOne(context.Background(), env, s, w, slots); err != nil {
			t.Fatalf("drainOne: %v\n%s", err, out.String())
		}
	}
	c, err := s.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != store.CommandQueued {
		t.Errorf("gate command is %s, want queued\n%s", c.State, out.String())
	}
	if _, err := os.Stat(counter); !os.IsNotExist(err) {
		t.Errorf("check_cmd ran under the watch (stat: %v)", err)
	}
	var kinds []string
	q, err := s.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, x := range q {
		kinds = append(kinds, x.Kind+":"+x.State)
	}
	if len(kinds) != 1 || kinds[0] != store.CommandGate+":"+store.CommandQueued {
		t.Errorf("queue = %v, want only the queued gate command", kinds)
	}
}
