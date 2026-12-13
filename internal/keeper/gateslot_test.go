package keeper

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

const gateSlotPipelinePoll = time.Millisecond

// gateSlotPipelineWriter is a progress writer safe to read while Combined writes to it.
type gateSlotPipelineWriter struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (w *gateSlotPipelineWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.Write(p)
}

func (w *gateSlotPipelineWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

// gateSlotPipelineHold takes the only gate slot as another holder would; it fails the test
// when a slot was left held. Release it with the returned func.
func gateSlotPipelineHold(t *testing.T, s *store.Store) func() {
	t.Helper()
	release, err := s.AcquireGateSlot(context.Background(), store.GateHolder{TaskID: "other", Attempt: 1, PID: os.Getpid()},
		1, gateSlotPipelinePoll, func() { t.Error("the test's own slot had to wait: a slot was left held") })
	if err != nil {
		t.Fatal(err)
	}
	return func() {
		if err := release(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestGateSlotCombinedCheckWaitsForASlot(t *testing.T) {
	t.Parallel()
	marker := filepath.Join(t.TempDir(), "gate-ran")
	e := combinedSetup(t, "touch '"+marker+"'", []string{"a", "b"}, nil)
	out := &gateSlotPipelineWriter{}
	e.o.Out = out
	e.o.Pipeline = &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Home: t.TempDir(),
		MaxParallelGates: e.o.Cfg.MaxParallelGates, GateSlotPoll: gateSlotPipelinePoll}

	release := gateSlotPipelineHold(t, e.o.Store)
	type result struct {
		res CombinedResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := Combined(context.Background(), e.o)
		done <- result{res, err}
	}()
	deadline := time.Now().Add(2 * time.Minute)
	for !strings.Contains(out.String(), "waits for a free gate slot") {
		if time.Now().After(deadline) {
			t.Fatalf("the combined check never waited for a gate slot:\n%s", out)
		}
		time.Sleep(gateSlotPipelinePoll)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("the combined gate ran while every slot was held (stat: %v)", err)
	}
	release()
	var r result
	select {
	case r = <-done:
	case <-time.After(2 * time.Minute):
		t.Fatalf("the combined check did not end:\n%s", out)
	}
	if r.err != nil || !r.res.Ran || !r.res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", r.res, r.err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("the combined gate did not run: %v", err)
	}
	gateSlotPipelineHold(t, e.o.Store)()
	e.assertNoThrowaway(t)
}

func TestGateSlotCombinedCheckReleasesSlotAfterRedProbes(t *testing.T) {
	t.Parallel()
	// No pipeline: the slot comes from the store with max_parallel_gates from the config.
	e := combinedSetup(t, "test ! -f b.txt", []string{"a", "b"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil || res.Passed || res.Culprit == "" || len(res.Probes) < 2 {
		t.Fatalf("Combined = %+v, %v\n%s", res, err, e.out)
	}
	gateSlotPipelineHold(t, e.o.Store)()
}

func TestGateSlotCombinedCheckWaitEndsWhenCancelled(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	out := &gateSlotPipelineWriter{}
	e.o.Out = out
	e.o.Pipeline = &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Home: t.TempDir(), GateSlotPoll: gateSlotPipelinePoll}
	release := gateSlotPipelineHold(t, e.o.Store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		_, err := Combined(ctx, e.o)
		done <- err
	}()
	deadline := time.Now().Add(2 * time.Minute)
	for !strings.Contains(out.String(), "waits for a free gate slot") {
		if time.Now().After(deadline) {
			t.Fatalf("the combined check never waited for a gate slot:\n%s", out)
		}
		time.Sleep(gateSlotPipelinePoll)
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "gate slot") {
			t.Fatalf("Combined err = %v, want the cancelled wait for a gate slot", err)
		}
	case <-time.After(2 * time.Minute):
		t.Fatal("the combined check kept waiting after cancellation")
	}
	release()
	gateSlotPipelineHold(t, e.o.Store)()
	e.assertNoThrowaway(t)
}

// gateSlotRerunWriter tries to take the only gate slot whenever a re-run is announced.
type gateSlotRerunWriter struct {
	s            *store.Store
	reruns, held int
}

func (w *gateSlotRerunWriter) Write(p []byte) (int, error) {
	if !strings.Contains(string(p), "re-running") {
		return len(p), nil
	}
	w.reruns++
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	release, err := w.s.AcquireGateSlot(ctx, store.GateHolder{TaskID: "other", Attempt: 1, PID: os.Getpid()},
		1, gateSlotPipelinePoll, func() { w.held++; cancel() })
	if err == nil {
		return len(p), release()
	}
	return len(p), nil
}

func TestGateSlotCombinedCheckHoldsSlotDuringRerun(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "test ! -f b.txt", []string{"a", "b"}, nil)
	e.o.Cfg.MaxParallelGates = 1
	out := &gateSlotRerunWriter{s: e.o.Store}
	e.o.Out = out
	if res, err := Combined(context.Background(), e.o); err != nil || res.Passed {
		t.Fatalf("Combined = %+v, %v", res, err)
	}
	if out.reruns == 0 || out.held != out.reruns {
		t.Fatalf("the slot was held during %d of %d re-runs", out.held, out.reruns)
	}
	gateSlotPipelineHold(t, e.o.Store)()
}
