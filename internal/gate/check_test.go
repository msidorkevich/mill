package gate

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
)

const (
	checkTree = "tree1"
	checkFP   = "fp1"
)

// checkStore opens a store on a temporary path; every slot holder counts as alive.
func checkStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Errorf("close store: %v", err)
		}
	})
	return s
}

// checkCmd returns gate options running cmd in a temporary directory.
func checkCmd(t *testing.T, cmd string) Options {
	t.Helper()
	return Options{
		Host:    host.NewExec(),
		Dir:     t.TempDir(),
		Cmds:    []string{cmd},
		LogDir:  t.TempDir(),
		Env:     host.WorkerEnv(),
		Timeout: 10 * time.Second,
	}
}

func checkHolder(task string) store.GateHolder {
	return store.GateHolder{TaskID: task, Attempt: 1, PID: os.Getpid()}
}

func checkSlot(s *store.Store, task string) *Slot {
	return &Slot{Store: s, Holder: checkHolder(task), Max: 1, Poll: time.Millisecond}
}

func checkReuse(s *store.Store) *Reuse {
	return &Reuse{Store: s, Tree: checkTree, Fingerprint: checkFP}
}

// checkSlotFree reports whether a gate slot (of max 1) is free, without waiting for one.
func checkSlotFree(t *testing.T, s *store.Store) bool {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, err := s.AcquireGateSlot(ctx, checkHolder("probe"), 1, time.Millisecond, cancel)
	if err != nil {
		if ctx.Err() != nil {
			return false
		}
		t.Fatalf("probe gate slot: %v", err)
	}
	if err := release(); err != nil {
		t.Fatalf("release probe slot: %v", err)
	}
	return true
}

// checkPassed reports whether a pass is stored for checkTree and checkFP.
func checkPassed(t *testing.T, s *store.Store) bool {
	t.Helper()
	_, ok, err := s.PassedGate(context.Background(), checkTree, checkFP)
	if err != nil {
		t.Fatal(err)
	}
	return ok
}

// checkWaitFile polls until path exists; it reports false when the deadline passes first.
func checkWaitFile(path string) bool {
	deadline := time.Now().Add(10 * time.Second)
	for {
		if _, err := os.Stat(path); err == nil {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(time.Millisecond)
	}
}

type checkLeftovers func(ctx context.Context, step string, g Result) error

func (f checkLeftovers) RecordLeftovers(ctx context.Context, step string, g Result) error {
	return f(ctx, step, g)
}

func TestCheckReusedGateTakesNoSlotAndRunsNoCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := checkStore(t)
	stored := Result{Passed: true, Commands: []CmdResult{{Cmd: "make check", LogPath: "x"}}}
	res, err := json.Marshal(stored)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordGatePass(ctx, checkTree, checkFP, "g1/earlier", res); err != nil {
		t.Fatal(err)
	}
	// Another holder has the only slot: a reuse must not wait for it.
	release, err := s.AcquireGateSlot(ctx, checkHolder("g1/other"), 1, time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := release(); err != nil {
			t.Errorf("release: %v", err)
		}
	}()

	marker := filepath.Join(t.TempDir(), "ran")
	var steps []string
	var from string
	r := Request{
		Options: checkCmd(t, "touch "+marker),
		Reuse:   checkReuse(s),
		Slot:    checkSlot(s, "g1/task"),
		OnAcquired: func() error {
			steps = append(steps, "acquired")
			return nil
		},
		Record: func(context.Context, Result) error {
			steps = append(steps, "record")
			return nil
		},
		RecordPass: true,
		Then: func(context.Context, Result) error {
			steps = append(steps, "then")
			return nil
		},
	}
	r.Slot.OnWait = func() { steps = append(steps, "wait") }
	r.Reuse.OnReuse = func(_ context.Context, g Result, reusedFrom string) error {
		steps = append(steps, "reuse")
		from = reusedFrom
		return nil
	}
	out, err := Check(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	if !out.Reused || !out.Result.Passed || len(out.Result.Commands) != 1 || out.Result.Commands[0].Cmd != "make check" {
		t.Fatalf("outcome = %+v", out)
	}
	if !out.Started.IsZero() {
		t.Fatalf("started = %v, want zero for a reused gate", out.Started)
	}
	if from != "g1/earlier" {
		t.Fatalf("reused from %q, want g1/earlier", from)
	}
	if !slices.Equal(steps, []string{"reuse"}) {
		t.Fatalf("steps = %q, want only the reuse", steps)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the gate command ran on a reuse (stat: %v)", err)
	}
}

func TestCheckRejectsAnUnreadableOrFailedStoredGate(t *testing.T) {
	t.Parallel()
	for name, stored := range map[string]string{
		"unreadable": `{"passed": `,
		"not a pass": `{"passed": false}`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			s := checkStore(t)
			if err := s.RecordGatePass(ctx, checkTree, checkFP, "g1/earlier", json.RawMessage(stored)); err != nil {
				t.Fatal(err)
			}
			marker := filepath.Join(t.TempDir(), "ran")
			out, err := Check(ctx, Request{Options: checkCmd(t, "touch "+marker), Reuse: checkReuse(s)})
			if err == nil || out.Reused {
				t.Fatalf("outcome = %+v, err = %v; want an error", out, err)
			}
			if _, err := os.Stat(marker); !os.IsNotExist(err) {
				t.Fatalf("the gate ran after a bad stored result (stat: %v)", err)
			}
		})
	}
}

func TestCheckRunsStepsInOrder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := checkStore(t)
	// Another holder has the only slot; it frees it once Check starts waiting, which shows
	// Check looked for a reuse and then waited for the slot.
	other, err := s.AcquireGateSlot(ctx, checkHolder("g1/other"), 1, time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}

	marker := filepath.Join(t.TempDir(), "ran")
	opts := checkCmd(t, "touch "+marker)
	opts.reap = func(string, time.Duration, time.Duration) ([]host.Leftover, error) {
		return []host.Leftover{{PID: 1, Command: "sleep"}}, nil
	}
	clock := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	var steps []string
	r := Request{
		Options: opts,
		Now: func() time.Time {
			steps = append(steps, "run")
			return clock
		},
		Reuse: checkReuse(s),
		Slot:  checkSlot(s, "g1/task"),
		OnAcquired: func() error {
			if checkSlotFree(t, s) {
				t.Error("OnAcquired ran without the slot held")
			}
			steps = append(steps, "acquired")
			return nil
		},
		Leftovers: checkLeftovers(func(ctx context.Context, step string, g Result) error {
			if _, err := os.Stat(marker); err != nil {
				t.Errorf("leftovers recorded before the run: %v", err)
			}
			if step != "gate" {
				t.Errorf("leftover step = %q, want gate", step)
			}
			if len(g.Commands) != 1 || !slices.Equal(g.Commands[0].Leftover, []string{"sleep"}) {
				t.Errorf("leftovers got %+v", g)
			}
			steps = append(steps, "leftovers")
			return nil
		}),
		Record: func(_ context.Context, g Result) error {
			if checkPassed(t, s) {
				t.Error("the pass was recorded before the result event")
			}
			steps = append(steps, "record")
			return nil
		},
		RecordPass: true,
		Then: func(_ context.Context, g Result) error {
			if checkPassed(t, s) {
				steps = append(steps, "pass recorded")
			}
			if checkSlotFree(t, s) {
				t.Error("Then ran without the slot held")
			}
			steps = append(steps, "then")
			return nil
		},
	}
	r.Slot.OnWait = func() {
		steps = append(steps, "wait")
		if err := other(); err != nil {
			t.Errorf("release the other slot: %v", err)
		}
	}
	out, err := Check(ctx, r)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"wait", "acquired", "run", "leftovers", "record", "pass recorded", "then"}
	if !slices.Equal(steps, want) {
		t.Fatalf("steps = %q, want %q", steps, want)
	}
	if out.Reused || out.Interrupted || !out.Result.Passed || !out.Started.Equal(clock) {
		t.Fatalf("outcome = %+v", out)
	}
	if !checkSlotFree(t, s) {
		t.Fatal("the slot was not released after a pass")
	}
	prev, ok, err := s.PassedGate(ctx, checkTree, checkFP)
	if err != nil || !ok || prev.TaskID != "g1/task" {
		t.Fatalf("stored pass = %+v, %v, %v; want one by g1/task", prev, ok, err)
	}
}

func TestCheckReleasesSlotAndRecordsNoPassOnFailure(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := checkStore(t)
	var recorded, then bool
	out, err := Check(ctx, Request{
		Options:    checkCmd(t, "exit 3"),
		Reuse:      checkReuse(s),
		Slot:       checkSlot(s, "g1/task"),
		Record:     func(context.Context, Result) error { recorded = true; return nil },
		RecordPass: true,
		Then:       func(context.Context, Result) error { then = true; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || out.Interrupted || !recorded || !then {
		t.Fatalf("outcome = %+v, recorded %v, then %v", out, recorded, then)
	}
	if checkPassed(t, s) {
		t.Fatal("a failed gate was recorded as a pass")
	}
	if !checkSlotFree(t, s) {
		t.Fatal("the slot was not released after a failure")
	}
}

func TestCheckReleasesSlotWhenCancelledDuringRun(t *testing.T) {
	t.Parallel()
	s := checkStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	started := filepath.Join(t.TempDir(), "started")
	go func() {
		if !checkWaitFile(started) {
			t.Errorf("%s did not appear", started)
		}
		cancel()
	}()
	var recordCtxErr error
	out, err := Check(ctx, Request{
		Options: checkCmd(t, "touch "+started+"; sleep 30"),
		Reuse:   checkReuse(s),
		Slot:    checkSlot(s, "g1/task"),
		Record: func(ctx context.Context, g Result) error {
			recordCtxErr = ctx.Err()
			return nil
		},
		RecordPass: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed || out.Interrupted {
		t.Fatalf("outcome = %+v", out)
	}
	if !errors.Is(recordCtxErr, context.Canceled) {
		t.Fatalf("Record got ctx error %v, want the original cancelled ctx", recordCtxErr)
	}
	if checkPassed(t, s) {
		t.Fatal("an interrupted gate was recorded as a pass")
	}
	if !checkSlotFree(t, s) {
		t.Fatal("the slot was not released after a cancelled run")
	}
}

func TestCheckRecordsNoPassForAPassingGateWhenCtxIsDone(t *testing.T) {
	t.Parallel()
	s := checkStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out, err := Check(ctx, Request{
		Options: checkCmd(t, "true"),
		Reuse:   checkReuse(s),
		Slot:    checkSlot(s, "g1/task"),
		// The interruption lands after the run, before the pass record.
		Record:     func(context.Context, Result) error { cancel(); return nil },
		RecordPass: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Result.Passed {
		t.Fatalf("outcome = %+v", out)
	}
	if checkPassed(t, s) {
		t.Fatal("a gate interrupted before its pass record was recorded as a pass")
	}
}

func TestCheckReleasesSlotWhenWaitIsInterrupted(t *testing.T) {
	t.Parallel()
	s := checkStore(t)
	bg := context.Background()
	other, err := s.AcquireGateSlot(bg, checkHolder("g1/other"), 1, time.Millisecond, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(bg)
	defer cancel()
	marker := filepath.Join(t.TempDir(), "ran")
	var acquired bool
	r := Request{
		Options:    checkCmd(t, "touch "+marker),
		Reuse:      checkReuse(s),
		Slot:       checkSlot(s, "g1/task"),
		OnAcquired: func() error { acquired = true; return nil },
		RecordPass: true,
	}
	r.Slot.OnWait = cancel
	out, err := Check(ctx, r)
	if !errors.Is(err, context.Canceled) || !out.Interrupted {
		t.Fatalf("outcome = %+v, err = %v; want an interrupted wait", out, err)
	}
	if acquired {
		t.Fatal("OnAcquired ran without a slot")
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the gate ran after an interrupted wait (stat: %v)", err)
	}
	if err := other(); err != nil {
		t.Fatal(err)
	}
	if !checkSlotFree(t, s) {
		t.Fatal("a slot row was left after the interrupted wait")
	}
}

func TestCheckEndsOnLeftoverError(t *testing.T) {
	t.Parallel()
	s := checkStore(t)
	boom := errors.New("leftovers broke")
	var recorded bool
	_, err := Check(context.Background(), Request{
		Options:    checkCmd(t, "true"),
		Reuse:      checkReuse(s),
		Slot:       checkSlot(s, "g1/task"),
		Leftovers:  checkLeftovers(func(context.Context, string, Result) error { return boom }),
		Record:     func(context.Context, Result) error { recorded = true; return nil },
		RecordPass: true,
	})
	if !errors.Is(err, boom) || recorded {
		t.Fatalf("err = %v, recorded %v; want the leftover error and no record", err, recorded)
	}
	if checkPassed(t, s) {
		t.Fatal("a pass was recorded after a leftover error")
	}
	if !checkSlotFree(t, s) {
		t.Fatal("the slot was not released after a leftover error")
	}
}
