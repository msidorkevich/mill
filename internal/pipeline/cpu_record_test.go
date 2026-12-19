package pipeline

import (
	"context"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// cpurHost runs every process on the exec host and reports a fixed CPU time for it: cpu when
// known, an unknown CPU time otherwise.
type cpurHost struct {
	host.Host
	cpu   time.Duration
	known bool
}

func (h cpurHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	inner, err := h.Host.Start(ctx, spec)
	if err != nil {
		return nil, err
	}
	return cpurHandle{Handle: inner, cpu: h.cpu, known: h.known}, nil
}

type cpurHandle struct {
	host.Handle
	cpu   time.Duration
	known bool
}

func (h cpurHandle) Wait() (host.Exit, error) {
	ex, err := h.Handle.Wait()
	ex.CPU, ex.CPUKnown = h.cpu, h.known
	return ex, err
}

// cpurScript is a passing implementer and verifier script; agentMS is the CPU time the
// implementer's host reports in milliseconds, nil for unknown.
func cpurScript(agentMS *int) runner.Script {
	step := impl(map[string]string{"hello.txt": "hello\n"})
	step.CPUMS = agentMS
	return runner.Script{
		runner.RoleImplementer: {step},
		runner.RoleVerifier:    {verdict("pass")},
	}
}

// cpurImplementerCPU runs task id to the end and returns the stored CPU time of its
// implementer attempt (nil when unknown).
func cpurImplementerCPU(t *testing.T, e *env, id string) *time.Duration {
	t.Helper()
	if out := e.run(t, id); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	atts, err := e.p.Store.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range atts {
		if a.Role == string(runner.RoleImplementer) {
			return a.CPU
		}
	}
	t.Fatalf("no implementer attempt of %s", id)
	return nil
}

func cpurWant(t *testing.T, got *time.Duration, want time.Duration) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("stored CPU time = %v, want %s", got, want)
	}
}

func TestCPURecordStoresAgentCPUTimeTheHostReported(t *testing.T) {
	t.Parallel()
	ms := 1200
	e := setup(t, `grep -q hello hello.txt`, cpurScript(&ms), nil)
	// The gate's CPU time is unknown here, so the stored value is the agent's alone.
	e.p.Host = cpurHost{Host: host.NewExec()}
	e.task(t, "hello")
	cpurWant(t, cpurImplementerCPU(t, e, "hello"), 1200*time.Millisecond)
}

func TestCPURecordStoresGateCPUTimeWithTheAttempt(t *testing.T) {
	t.Parallel()
	ms := 1200
	e := setup(t, `grep -q hello hello.txt`, cpurScript(&ms), nil)
	e.p.Host = cpurHost{Host: host.NewExec(), cpu: 700 * time.Millisecond, known: true}
	e.task(t, "hello")
	cpurWant(t, cpurImplementerCPU(t, e, "hello"), 1900*time.Millisecond)
}

func TestCPURecordKeepsUnknownAgentCPUUnknown(t *testing.T) {
	t.Parallel()
	e := setup(t, `grep -q hello hello.txt`, cpurScript(nil), nil)
	e.p.Host = cpurHost{Host: host.NewExec(), cpu: 700 * time.Millisecond, known: true}
	e.task(t, "hello")
	if got := cpurImplementerCPU(t, e, "hello"); got != nil {
		t.Fatalf("stored CPU time = %s, want unknown", *got)
	}
}

func TestCPURecordGateResultCarriesCPUTime(t *testing.T) {
	t.Parallel()
	run := func(h host.Host) gate.Result {
		return gate.Run(context.Background(), gate.Options{
			Host: h, Dir: t.TempDir(), Cmds: []string{"true", "true"}, LogDir: t.TempDir(), Timeout: time.Hour,
		})
	}
	g := run(cpurHost{Host: host.NewExec(), cpu: 300 * time.Millisecond, known: true})
	if !g.Passed || !g.CPUKnown || g.CPU != 600*time.Millisecond {
		t.Fatalf("gate CPU = %s (known %v), want 600ms known; result %+v", g.CPU, g.CPUKnown, g)
	}
	g = run(cpurHost{Host: host.NewExec()})
	if !g.Passed || g.CPUKnown || g.CPU != 0 {
		t.Fatalf("gate CPU = %s (known %v), want unknown; result %+v", g.CPU, g.CPUKnown, g)
	}
}
