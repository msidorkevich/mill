package keeper

import (
	"context"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/sysload"
	"github.com/msidorkevich/mill/internal/testenv"
)

// stepCall is one call of Options.Step.
type stepCall struct{ step, waitsOn string }

// stepRecorder is a fake Options.Step that records its calls.
type stepRecorder struct {
	mu    sync.Mutex
	calls []stepCall
}

func (r *stepRecorder) step(step, waitsOn string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.calls = append(r.calls, stepCall{step, waitsOn})
}

func (r *stepRecorder) all() []stepCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.calls)
}

// has reports whether a call matches step and a waitsOn that starts with waits.
func (r *stepRecorder) has(step, waits string) bool {
	for _, c := range r.all() {
		if c.step == step && strings.HasPrefix(c.waitsOn, waits) && (waits != "" || c.waitsOn == "") {
			return true
		}
	}
	return false
}

func (r *stepRecorder) endsEmpty(t *testing.T) {
	t.Helper()
	calls := r.all()
	if len(calls) == 0 || calls[len(calls)-1] != (stepCall{}) {
		t.Fatalf("step calls = %v, want the last to be an empty step", calls)
	}
}

func TestKeeperStepCombinedCheckReportsTheLoadItWaitsOn(t *testing.T) {
	t.Setenv(config.MaxLoadEnv, "")
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	maxLoad := 16.0
	e.o.Cfg.GateMaxLoad = &maxLoad
	e.o.Cfg.GateLoadWait = config.Duration{Duration: time.Minute}
	fake := sysload.NewFake(0, sysload.Memory{TotalRAM: 16 << 30, Available: 8 << 30}, 4)
	fake.Loads = []float64{109, 109, 50, 1}
	e.o.LoadProbe, e.o.LoadPoll = fake, time.Millisecond
	rec := &stepRecorder{}
	e.o.Step = rec.step
	if res, err := Combined(context.Background(), e.o); err != nil || !res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", res, err, e.out)
	}
	for _, want := range []string{"load (109.0 > gate_max_load 16)", "load (50.0 > gate_max_load 16)"} {
		if !rec.has("combined check", want) {
			t.Errorf("no report of waiting on %q: %v", want, rec.all())
		}
	}
	n := 0
	for _, c := range rec.all() {
		if c.waitsOn == "load (109.0 > gate_max_load 16)" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("an unchanged wait was reported %d times: %v", n, rec.all())
	}
	rec.endsEmpty(t)
}

func TestKeeperStepCombinedCheckReportsTheGateSlotItWaitsOn(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	out := &gateSlotPipelineWriter{}
	e.o.Out = out
	e.o.Pipeline = &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Home: t.TempDir(),
		MaxParallelGates: e.o.Cfg.MaxParallelGates, GateSlotPoll: gateSlotPipelinePoll}
	rec := &stepRecorder{}
	e.o.Step = rec.step
	release := gateSlotPipelineHold(t, e.o.Store)
	done := make(chan error, 1)
	go func() {
		_, err := Combined(context.Background(), e.o)
		done <- err
	}()
	testenv.Eventually(t, "the combined check to report the gate slot", func() bool {
		return rec.has("combined check", "gate slot")
	})
	release()
	if err := testenv.Receive(t, "the end of the combined check", done); err != nil {
		t.Fatalf("Combined: %v\n%s", err, out)
	}
	rec.endsEmpty(t)
}

func TestKeeperStepGateReportsTheGateSlotItWaitsOn(t *testing.T) {
	t.Parallel()
	// The resolver changes code, so the keeper itself gates the restacked branch.
	e := setup(t, "grep -q 'main task' shared.txt", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	e.moveMain(t, "shared.txt", mainSide)
	e.o.MaxParallelGates, e.o.GateSlotPoll = 1, gateSlotPipelinePoll
	rec := &stepRecorder{}
	e.o.Step = rec.step
	release := gateSlotPipelineHold(t, e.o.Store)
	done := make(chan error, 1)
	go func() {
		_, err := Pass(context.Background(), e.o)
		done <- err
	}()
	step := "keeper gate " + taskID
	testenv.Eventually(t, "the pass to report the gate slot", func() bool {
		return rec.has(step, "gate slot")
	})
	release()
	if err := testenv.Receive(t, "the end of the pass", done); err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if !rec.has("restack "+taskID, "") {
		t.Errorf("no restack step: %v", rec.all())
	}
	rec.endsEmpty(t)
}

func TestKeeperStepCIFixerReportsItsTask(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	rec := &stepRecorder{}
	e.o.Step = rec.step
	if _, err := Pass(context.Background(), e.o); err != nil {
		t.Fatalf("Pass: %v\n%s", err, e.out)
	}
	if !rec.has("CI fixer "+taskID, "") {
		t.Fatalf("no CI fixer step: %v", rec.all())
	}
	rec.endsEmpty(t)
}

func TestKeeperStepPassReportsAnEmptyStepOnError(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{})
	e.o.Pipeline = nil // the pass fails at once
	rec := &stepRecorder{}
	e.o.Step = rec.step
	if _, err := Pass(context.Background(), e.o); err == nil {
		t.Fatal("Pass without a pipeline succeeded")
	}
	rec.endsEmpty(t)
}

func TestKeeperStepNilChangesNothingInTheOutput(t *testing.T) {
	t.Parallel()
	run := func(step func(string, string)) string {
		e := rebasedByRerere(t, "true")
		e.o.Step = step
		if _, err := Pass(context.Background(), e.o); err != nil {
			t.Fatalf("Pass: %v\n%s", err, e.out)
		}
		// The commit ids differ between runs.
		return regexp.MustCompile(`[0-9a-f]{8}`).ReplaceAllString(e.out.String(), "<sha>")
	}
	rec := &stepRecorder{}
	if with, without := run(rec.step), run(nil); without != with {
		t.Fatalf("output differs:\nwithout Step:\n%s\nwith Step:\n%s", without, with)
	}
}
