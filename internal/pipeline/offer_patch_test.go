package pipeline

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func implementerPrompts(e *env) []string {
	var out []string
	for _, c := range e.fake.Calls() {
		if c.Role == runner.RoleImplementer {
			out = append(out, c.Prompt)
		}
	}
	return out
}

func TestNextAttemptPromptOffersSavedPatch(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"}), impl(map[string]string{"hello.txt": "hello again\n"})},
		runner.RoleVerifier:    {verdict("fail", "nope"), verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 5 })
	e.task(t, "t1")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	e.p.Runner = &dirtyStopRunner{fake: e.fake, stop: cancel}
	out, err := e.p.Run(ctx, "t1")
	if err != nil || out.Status != store.TaskBlocked {
		t.Fatalf("first run = %+v, %v; want blocked\n%s", out, err, e.out)
	}
	if out, err = e.p.Run(testenv.HangContext(t), "t1"); err != nil {
		t.Fatalf("second run = %+v, %v\n%s", out, err, e.out)
	}

	prompts := implementerPrompts(e)
	if len(prompts) < 2 {
		t.Fatalf("implementer prompts = %d, want at least 2\n%s", len(prompts), e.out)
	}
	for _, want := range []string{"partial.txt", "+wip"} {
		if !strings.Contains(prompts[0], want) {
			t.Errorf("prompt of the attempt after the saved patch lacks %q:\n%s", want, prompts[0])
		}
	}
	if !strings.Contains(e.out.String(), "t1 a2 implement offered the saved patch of attempt 1 (1 file(s))") {
		t.Errorf("no offer line in the log:\n%s", e.out)
	}
	if strings.Contains(prompts[1], "partial.txt") || strings.Contains(prompts[1], "+wip") {
		t.Errorf("a later attempt's prompt offers the patch again:\n%s", prompts[1])
	}
}

func TestOversizedSavedPatchIsTruncatedInPrompt(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	}, func(c *config.Config) { c.MaxAttempts = 5 })
	e.task(t, "t1")
	ctx, cancel := context.WithCancel(testenv.HangContext(t))
	defer cancel()
	e.p.Runner = &bigStopRunner{fake: e.fake, stop: cancel}
	if out, err := e.p.Run(ctx, "t1"); err != nil || out.Status != store.TaskBlocked {
		t.Fatalf("first run = %+v, %v; want blocked\n%s", out, err, e.out)
	}
	if out, err := e.p.Run(testenv.HangContext(t), "t1"); err != nil {
		t.Fatalf("second run = %+v, %v\n%s", out, err, e.out)
	}
	p := implementerPrompts(e)[0]
	if !strings.Contains(p, "cut off") || strings.Contains(p, "TAILMARK") {
		t.Errorf("prompt does not mark and cut the oversized patch (cut off=%v, tail=%v)", strings.Contains(p, "cut off"), strings.Contains(p, "TAILMARK"))
	}
}

// bigStopRunner plays its first implementer call as an agent that writes a file larger than
// prompt.SavedPatchLimit, stops the run and waits for the cancellation.
type bigStopRunner struct {
	fake *runner.Fake
	stop func()
	done bool
}

func (r *bigStopRunner) Name() string { return r.fake.Name() }

func (r *bigStopRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if r.done || req.Role != runner.RoleImplementer {
		return r.fake.Run(ctx, req)
	}
	r.done = true
	big := strings.Repeat("x", prompt.SavedPatchLimit+1000) + "TAILMARK\n"
	if err := os.WriteFile(filepath.Join(req.Dir, "big.txt"), []byte(big), 0o644); err != nil {
		return runner.Result{}, err
	}
	r.stop()
	<-ctx.Done()
	return runner.Result{Status: runner.StatusCancelled, Error: ctx.Err().Error()}, nil
}
