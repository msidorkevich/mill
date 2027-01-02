package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// cspSetup is a combined check of a and b that queues its probes and checks for merged and
// moved branches every few milliseconds.
func cspSetup(t *testing.T, checkCmd string) *cmsEnv {
	t.Helper()
	e := cmsSetup(t, checkCmd, nil)
	e.o.QueueWork = true
	e.o.GateSlotPoll = time.Millisecond
	return e
}

// cspExecutor runs the queued gates of e in a gate executor until the test ends. The returned
// stop ends it earlier and waits for the gates it runs.
func cspExecutor(t *testing.T, e *cmsEnv) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	x := &gatecmd.Executor{
		Deps: gatecmd.Deps{Store: e.o.Store, Config: func() config.Config { return e.o.Cfg }, Paths: e.o.Paths,
			Host: host.NewExec(), Home: t.TempDir()},
		Claimer: store.NewClaimer("gate"), Poll: time.Millisecond, MaxGates: func() int { return 1 },
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		if err := x.Run(ctx); err != nil {
			t.Errorf("gate executor: %v", err)
		}
	}()
	stop = func() {
		cancel()
		<-ended
	}
	t.Cleanup(stop)
	return stop
}

// cspWaitPID waits for the pid the blocking gate (probeMergeBlockingGate) writes, and kills
// that process when the test ends with it still running.
func cspWaitPID(t *testing.T, pidFile string, end testenv.End) int {
	t.Helper()
	var raw []byte
	testenv.EventuallyUntil(t, "the start of the probe's gate", func() bool {
		b, err := os.ReadFile(pidFile)
		raw = b
		return err == nil
	}, end)
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		t.Fatalf("pid file %s: %v", pidFile, err)
	}
	t.Cleanup(func() {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			t.Errorf("kill gate process %d: %v", pid, err)
		}
	})
	return pid
}

// cspRunningProbe returns the probe's gate command, which an executor is running.
func cspRunningProbe(t *testing.T, e *cmsEnv) store.Command {
	t.Helper()
	q, err := e.o.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 1 || q[0].State != store.CommandRunning {
		t.Fatalf("command queue = %+v, want the running probe alone", q)
	}
	return q[0]
}

// cspAssertSkipped checks that command id ended skipped with a reason holding want, and that no
// gate command is queued or running.
func cspAssertSkipped(t *testing.T, e *cmsEnv, id int64, want string) store.Command {
	t.Helper()
	c, err := e.o.Store.CommandByID(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != store.CommandSkipped || !strings.Contains(c.Outcome, want) {
		t.Fatalf("probe command %d = %s %q, want skipped with %q\n%s", id, c.State, c.Outcome, want, e.out)
	}
	q, err := e.o.Store.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 0 {
		t.Fatalf("command queue = %+v, want it empty", q)
	}
	return c
}

// cspAssertMoved checks that the check r ended without a verdict because of reason.
func cspAssertMoved(t *testing.T, e *cmsEnv, r claimProbeResult, reason string) {
	t.Helper()
	if r.err != nil || !r.res.Ran || r.res.Passed || r.res.Verdict != "" || r.res.Deferred != reason || len(r.res.Stopped) != 0 {
		t.Fatalf("Combined = %+v, %v; want a check without verdict deferred with %q\n%s", r.res, r.err, reason, e.out)
	}
	d, ok := latestEventData(t, e.combinedEnv, "combined-stopped")
	if !ok || d["reason"] != "stopped: "+reason {
		t.Fatalf("combined-stopped = %v (found %v), want the reason %q", d, ok, "stopped: "+reason)
	}
	if n := cmsCheckedEvents(t, e); n != 0 {
		t.Fatalf("combined-checked events = %d, want none", n)
	}
	if claims := e.liveClaims(t); len(claims) != 0 {
		t.Fatalf("claims left after the stop: %+v", claims)
	}
}

func TestQueuedCombinedProbeIsSkippedWhenReadyBranchMoves(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, c := range []struct {
		name   string
		move   func(t *testing.T, e *cmsEnv, id string)
		reason string
	}{
		{"new head", func(t *testing.T, e *cmsEnv, id string) { restackBranch(t, e.o.Store, id) }, "moved"},
		{"new base", func(t *testing.T, e *cmsEnv, id string) {
			br, err := e.o.Store.GetBranch(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if err := e.o.Store.SetBranchBase(ctx, id, "other", br.BaseSHA); err != nil {
				t.Fatal(err)
			}
		}, "moved"},
		{"new base commit", func(t *testing.T, e *cmsEnv, id string) {
			if err := e.o.Store.SetBranchBase(ctx, id, "main", cmsHead(t, e, e.ids[0])); err != nil {
				t.Fatal(err)
			}
		}, "moved"},
		{"branch gone", func(t *testing.T, e *cmsEnv, id string) {
			if _, err := e.o.Store.DB().ExecContext(ctx, `DELETE FROM branches WHERE task_id = ?`, id); err != nil {
				t.Fatal(err)
			}
		}, "lost its branch"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			ran := filepath.Join(t.TempDir(), "ran")
			e := cspSetup(t, "touch "+testenv.Quote(ran))
			// The clock stands still, so the check never fetches again: the move alone ends it.
			e.o.Now = func() time.Time { return time.Unix(1000, 0) }
			b := e.ids[1]
			done, end := claimProbeRun(ctx, e.combinedEnv)
			cmd := queuedProbe(t, e.combinedEnv, end)
			c.move(t, e, b)

			r := testenv.Receive(t, "the end of the check after the move", done)
			reason := b + " " + c.reason + " during its probe"
			cspAssertMoved(t, e, r, reason)
			if n := e.fetches.Load(); n != 0 {
				t.Fatalf("fetches = %d, want none", n)
			}
			got := cspAssertSkipped(t, e, cmd.ID, reason)
			if !got.StartedAt.IsZero() {
				t.Fatalf("probe command %d started at %v, want it never run", got.ID, got.StartedAt)
			}
			if want := "gate command " + strconv.FormatInt(cmd.ID, 10) + " skipped"; !strings.Contains(e.out.String(), want) {
				t.Fatalf("output lacks %q:\n%s", want, e.out)
			}
			if _, err := os.Stat(ran); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("stat %s = %v, want the gate never run", ran, err)
			}
		})
	}
}

func TestQueuedCombinedProbeRunningInExecutorIsStoppedWhenReadyBranchMoves(t *testing.T) {
	t.Parallel()
	gateCmd, pidFile := probeMergeBlockingGate(t)
	e := cspSetup(t, gateCmd)
	stop := cspExecutor(t, e)
	done, end := claimProbeRun(context.Background(), e.combinedEnv)
	pid := cspWaitPID(t, pidFile, end)
	cmd := cspRunningProbe(t, e)
	restackBranch(t, e.o.Store, e.ids[0])

	r := testenv.Receive(t, "the end of the check after the move", done)
	probeMergeGone(t, pid)
	stop()
	reason := e.ids[0] + " moved during its probe"
	cspAssertMoved(t, e, r, reason)
	cspAssertSkipped(t, e, cmd.ID, reason)
	if want := "gate command " + strconv.FormatInt(cmd.ID, 10) + " stopped"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
}

func TestQueuedCombinedProbeRunningInExecutorIsStoppedWhenReadyBranchMerges(t *testing.T) {
	t.Parallel()
	gateCmd, pidFile := probeMergeBlockingGate(t)
	e := cspSetup(t, gateCmd)
	a := e.ids[0]
	head := cmsHead(t, e, a)
	git(t, e.root, "push", "-q", "origin", head+":refs/cms/a")
	stop := cspExecutor(t, e)
	done, end := claimProbeRun(context.Background(), e.combinedEnv)
	pid := cspWaitPID(t, pidFile, end)
	cmd := cspRunningProbe(t, e)
	git(t, e.root, "--git-dir="+e.bare, "update-ref", "refs/heads/main", head)

	r := testenv.Receive(t, "the end of the check after the merge", done)
	probeMergeGone(t, pid)
	stop()
	if r.err != nil || r.res.Verdict != "" || strings.Join(r.res.Stopped, " ") != a {
		t.Fatalf("Combined = %+v, %v; want a stopped check naming %s\n%s", r.res, r.err, a, e.out)
	}
	cspAssertSkipped(t, e, cmd.ID, "a ready branch merged during the check")
}

func TestCombinedProbeRunAtOnceIsStoppedWhenReadyBranchMoves(t *testing.T) {
	t.Parallel()
	gateCmd, pidFile := probeMergeBlockingGate(t)
	e := cmsSetup(t, gateCmd, nil)
	done, end := claimProbeRun(context.Background(), e.combinedEnv)
	pid := cspWaitPID(t, pidFile, end)
	restackBranch(t, e.o.Store, e.ids[1])

	r := testenv.Receive(t, "the end of the check after the move", done)
	probeMergeGone(t, pid)
	cspAssertMoved(t, e, r, e.ids[1]+" moved during its probe")
	e.assertNoThrowaway(t)
}

func TestCombinedInterruptedCheckLeavesNoProbeCommand(t *testing.T) {
	t.Parallel()
	for _, running := range []bool{false, true} {
		name := "queued"
		if running {
			name = "running"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			gateCmd, pidFile := probeMergeBlockingGate(t)
			e := cspSetup(t, gateCmd)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if running {
				cspExecutor(t, e)
			}
			done, end := claimProbeRun(ctx, e.combinedEnv)
			var cmd store.Command
			pid := 0
			if running {
				pid = cspWaitPID(t, pidFile, end)
				cmd = cspRunningProbe(t, e)
			} else {
				cmd = queuedProbe(t, e.combinedEnv, end)
			}
			cancel()

			r := testenv.Receive(t, "the end of the interrupted check", done)
			if !errors.Is(r.err, context.Canceled) {
				t.Fatalf("Combined = %+v, %v; want it interrupted\n%s", r.res, r.err, e.out)
			}
			cspAssertSkipped(t, e, cmd.ID, "interrupted")
			if running {
				probeMergeGone(t, pid)
			}
		})
	}
}

func TestQueuedCombinedProbeIsSkippedWhenBranchCannotBeRead(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := cspSetup(t, "true")
	// The clock stands still, so the merge check, which reads the branches too, never runs.
	e.o.Now = func() time.Time { return time.Unix(1000, 0) }
	done, end := claimProbeRun(ctx, e.combinedEnv)
	cmd := queuedProbe(t, e.combinedEnv, end)
	if _, err := e.o.Store.DB().ExecContext(ctx, `ALTER TABLE branches RENAME COLUMN head_sha TO unreadable`); err != nil {
		t.Fatal(err)
	}
	r := testenv.Receive(t, "the end of the check after the failed read", done)
	if r.err == nil || !strings.Contains(r.err.Error(), "combined check: read the branch of ") || r.res.Deferred != "" {
		t.Fatalf("Combined = %+v, %v; want the failed read of a ready branch\n%s", r.res, r.err, e.out)
	}
	cspAssertSkipped(t, e, cmd.ID, "the combined check failed")
}

func TestQueuedCombinedProbeInputHoldsMergedTasks(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e := cspSetup(t, "true")
	done, end := claimProbeRun(ctx, e.combinedEnv)
	cmd := queuedProbe(t, e.combinedEnv, end)
	cancel()
	testenv.Receive(t, "the end of the interrupted check", done)
	var in struct {
		Branches []string `json:"branches"`
	}
	if err := json.Unmarshal(cmd.Input, &in); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(in.Branches, e.ids) {
		t.Fatalf("branches of the probe's input = %v, want %v", in.Branches, e.ids)
	}
	if branches, ok := gatecmd.CombinedProbe(cmd); !ok || !slices.Equal(branches, e.ids) {
		t.Fatalf("CombinedProbe = %v, %v; want the probe of %v", branches, ok, e.ids)
	}
}

// A task's gate of the same tree is joined by the probe; it is not the check's to stop.
func TestCombinedStopLeavesJoinedTaskGateQueued(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := cspSetup(t, "true")
	id, err := gatecmd.Queue(ctx, e.o.Store, cgcInput(e.combinedEnv, cgcMergedCommit(t, e.combinedEnv), t.TempDir()), 0, "task gate", time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	out := &gateSlotPipelineWriter{}
	e.o.Out = out
	done, end := claimProbeRun(ctx, e.combinedEnv)
	testenv.EventuallyUntil(t, "the probe to join the task's gate", func() bool {
		return strings.Contains(out.String(), "queued as gate command "+strconv.FormatInt(id, 10)+"\n")
	}, end)
	restackBranch(t, e.o.Store, e.ids[1])
	r := testenv.Receive(t, "the end of the check after the move", done)
	cspAssertMoved(t, e, r, e.ids[1]+" moved during its probe")
	c, err := e.o.Store.CommandByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != store.CommandQueued {
		t.Fatalf("the task's gate command is %s (%s), want it still queued\n%s", c.State, c.Outcome, out)
	}
}

func TestQueuedCombinedProbeGivesVerdictWhenBranchesStay(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	started, fifo := filepath.Join(dir, "started"), filepath.Join(dir, "release")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo %s: %v", fifo, err)
	}
	// Opened for reading and writing, so neither this open nor the gate's blocks.
	release, err := os.OpenFile(fifo, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer release.Close()
	e := cspSetup(t, "touch "+testenv.Quote(started)+" && read -r _ < "+testenv.Quote(fifo))
	stop := cspExecutor(t, e)
	done, end := claimProbeRun(context.Background(), e.combinedEnv)
	testenv.EventuallyUntil(t, "the start of the probe's gate", func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, end)
	// Each fetch follows a read of the branches: the second one began while the gate ran.
	n := e.fetches.Load()
	testenv.EventuallyUntil(t, "two more checks of the branches", func() bool { return e.fetches.Load() >= n+2 }, end)
	if _, err := release.WriteString("go\n"); err != nil {
		t.Fatal(err)
	}
	r := testenv.Receive(t, "the verdict", done)
	stop()
	if r.err != nil || !r.res.Passed || r.res.Verdict != "green" || r.res.Deferred != "" || len(r.res.Stopped) != 0 {
		t.Fatalf("Combined = %+v, %v; want a green verdict\n%s", r.res, r.err, e.out)
	}
	if n := cmsCheckedEvents(t, e); n != 1 {
		t.Fatalf("combined-checked events = %d, want 1", n)
	}
}
