package integrate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

// grhHost records the names of the processes the gate starts.
type grhHost struct {
	host.Host
	names *[]string
}

func (h grhHost) Start(ctx context.Context, s host.ProcSpec) (host.Handle, error) {
	*h.names = append(*h.names, s.Name)
	return h.Host.Start(ctx, s)
}

// grhRequest is a request whose OnRerun collects the steps.
func grhRequest(t *testing.T, e *runEnv, steps *[]string, cmds ...string) gate.Request {
	req := e.request(t, cmds...)
	req.Options.OnRerun = func(ctx context.Context, step string) error {
		if err := ctx.Err(); err != nil {
			t.Errorf("OnRerun(%q) got a done context: %v", step, err)
		}
		*steps = append(*steps, step)
		return nil
	}
	return req
}

func TestRerunStepAnnouncedAndNamesTheRerun(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "go", `if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; `+goTestFail("TestFlaky")+`; fi; exit 0`)
	var steps, names []string
	req := grhRequest(t, e, &steps, "go test ./...")
	req.Options.Host = grhHost{req.Options.Host, &names}
	if _, err := Run(context.Background(), req, true, goRerunRule); err != nil {
		t.Fatal(err)
	}
	if want := []string{"re-run of 1 failed test", ""}; !slices.Equal(steps, want) {
		t.Fatalf("steps = %q, want %q", steps, want)
	}
	want := []string{"integrate test 1", "integrate test re-run of 1 failed test 1"}
	if !slices.Equal(names, want) {
		t.Fatalf("process names = %q, want %q", names, want)
	}
	e.removeAndCheck(t)
}

func TestRerunStepNotAnnouncedWhenTheGatePasses(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "green", `exit 0`)
	var steps []string
	if _, err := Run(context.Background(), grhRequest(t, e, &steps, "green"), true, nil); err != nil {
		t.Fatal(err)
	}
	if len(steps) != 0 {
		t.Fatalf("steps = %q, want none", steps)
	}
	e.removeAndCheck(t)
}

func TestRerunStepEndsWhenTheRerunIsCancelled(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "hang", `if [ ! -f "$STATE/ran" ]; then touch "$STATE/ran"; exit 1; fi; touch "$STATE/started"; `+testenv.WaitForFileUntilGoneScript(e.state, "never")+`; exit 1`)
	var steps []string
	req := grhRequest(t, e, &steps, "hang")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var err error
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, err = Run(ctx, req, true, nil)
	}()
	testenv.EventuallyUntil(t, "the re-run to start", func() bool {
		_, err := os.Stat(filepath.Join(e.state, "started"))
		return err == nil
	}, testenv.End{What: "Run returned", C: done})
	cancel()
	testenv.Receive(t, "Run to return after the context was cancelled", done)
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"re-run of 1 failed command", ""}; !slices.Equal(steps, want) {
		t.Fatalf("steps = %q, want %q", steps, want)
	}
	e.removeAndCheck(t)
}

func TestRerunStepErrorEndsTheRun(t *testing.T) {
	t.Parallel()
	e := newRunEnv(t)
	e.command(t, "red", `exit 1`)
	boom := errors.New("boom")
	req := e.request(t, "red")
	req.Options.OnRerun = func(context.Context, string) error { return boom }
	if _, err := Run(context.Background(), req, true, nil); !errors.Is(err, boom) {
		t.Fatalf("Run error = %v, want %v", err, boom)
	}
	e.removeAndCheck(t)
}
