package gatecmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// grsGate is a running gate whose command fails once and then, on its re-run, waits for the
// file release before it passes.
type grsGate struct {
	e       *env
	cmd     store.Command
	release string
	done    chan struct{}
	out     Outcome
	err     error
}

// grsStart runs the gate until its re-run has started. The clock of the gate moves one minute
// when the first run fails.
func grsStart(t *testing.T, ctx context.Context) *grsGate {
	t.Helper()
	e := setup(t)
	dir := t.TempDir()
	ran, started := filepath.Join(dir, "ran"), filepath.Join(dir, "started")
	g := &grsGate{e: e, release: filepath.Join(dir, "release"), done: make(chan struct{})}
	script := `if [ ! -f "` + ran + `" ]; then touch "` + ran + `"; exit 1; fi; touch "` + started + `"; ` +
		testenv.WaitForFileUntilGoneScript(dir, "release")
	g.cmd = e.queueAndClaim(t, e.input(t, script))
	d := e.d
	d.Now = func() time.Time {
		if _, err := os.Stat(ran); err == nil {
			return e.clock.Add(time.Minute)
		}
		return e.clock
	}
	go func() {
		defer close(g.done)
		g.out, g.err = RunQueued(ctx, d, g.cmd)
	}()
	testenv.EventuallyUntil(t, "the re-run to start", func() bool {
		_, err := os.Stat(started)
		return err == nil
	}, testenv.End{What: "RunQueued returned", C: g.done})
	return g
}

func (g *grsGate) command(t *testing.T) store.Command {
	t.Helper()
	c, err := g.e.s.CommandByID(context.Background(), g.cmd.ID)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (g *grsGate) finish(t *testing.T) {
	t.Helper()
	if err := os.WriteFile(g.release, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	testenv.Receive(t, "RunQueued to return", g.done)
}

func TestGateRerunStepIsOnTheCommandWhileTheRerunRuns(t *testing.T) {
	t.Parallel()
	g := grsStart(t, context.Background())
	c := g.command(t)
	if want := g.e.clock.Add(time.Minute); c.Step != "re-run of 1 failed command" || !c.StepSince.Equal(want) {
		t.Errorf("step %q since %v; want the re-run since %v", c.Step, c.StepSince, want)
	}
	g.finish(t)
	if g.err != nil || g.out.Status != store.CommandDone {
		t.Fatalf("RunQueued = %+v, %v; want done", g.out, g.err)
	}
	if c := g.command(t); c.Step != "" || !c.StepSince.IsZero() {
		t.Errorf("step %q since %v after the re-run; want none", c.Step, c.StepSince)
	}
}

func TestGateRerunStepIsClearedWhenTheRerunIsInterrupted(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g := grsStart(t, ctx)
	cancel()
	testenv.Receive(t, "RunQueued to return after the context was cancelled", g.done)
	if g.err == nil {
		t.Fatalf("RunQueued = %+v; want the interruption", g.out)
	}
	c := g.command(t)
	if c.State != store.CommandRunning || c.Step != "" || !c.StepSince.IsZero() {
		t.Errorf("command %s, step %q since %v; want running with no step", c.State, c.Step, c.StepSince)
	}
}
