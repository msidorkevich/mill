package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	prevNotesHeading = "## Where the previous attempt got to"
	prevNotesText    = "The cause is in parser.go; next I fix the loop."
)

// prevNotesRunner writes a raw stream with assistant text on every implementer call. When
// first is set it ends the first implementer call instead of the fake runner. Only that call
// sees its context end, so no other call can time out.
type prevNotesRunner struct {
	fake  *runner.Fake
	text  string
	first func(ctx context.Context) runner.Result
	calls *int
}

func (r prevNotesRunner) Name() string { return r.fake.Name() }

func (r prevNotesRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Role != runner.RoleImplementer {
		return r.fake.Run(context.WithoutCancel(ctx), req)
	}
	line, err := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{
		"content": []map[string]string{{"type": "text", "text": r.text}},
	}})
	if err != nil {
		return runner.Result{}, err
	}
	if err := os.MkdirAll(req.LogDir, 0o755); err != nil {
		return runner.Result{}, err
	}
	raw := filepath.Join(req.LogDir, "implementer.raw.jsonl")
	if err := os.WriteFile(raw, append(line, '\n'), 0o644); err != nil {
		return runner.Result{}, err
	}
	*r.calls++
	var res runner.Result
	if *r.calls == 1 && r.first != nil {
		// Record the call in the fake, so its prompt is listed with the others.
		if _, err := r.fake.Run(ctx, req); err != nil {
			return runner.Result{}, err
		}
		res = r.first(ctx)
	} else if res, err = r.fake.Run(context.WithoutCancel(ctx), req); err != nil {
		return runner.Result{}, err
	}
	res.RawPath = raw
	return res, nil
}

// prevNotesSecondPrompt checks that two implementer prompts were sent, the first without
// notes, and returns the second.
func prevNotesSecondPrompt(t *testing.T, e *env) string {
	t.Helper()
	ps := prompts(e.fake, runner.RoleImplementer)
	if len(ps) != 2 {
		t.Fatalf("implementer prompts = %d, want 2\n%s", len(ps), e.out)
	}
	if strings.Contains(ps[0], prevNotesHeading) {
		t.Fatalf("the first prompt has notes:\n%s", ps[0])
	}
	return ps[1]
}

func TestPrevNotesPassedOnAfterAnAttemptWithoutAResult(t *testing.T) {
	t.Parallel()
	long := strings.Repeat("x", 5000) + prevNotesText
	cases := []struct {
		name string
		// first ends the first implementer call; cancel interrupts the run.
		first func(cancel context.CancelFunc) func(context.Context) runner.Result
		// timeout is the first attempt's timeout; zero means one no loaded machine reaches.
		// The timeout case's agent waits for it, so however late it ends the outcome holds. That
		// attempt is retried within the same run; the others need a second run.
		timeout time.Duration
		status  string
	}{
		{"timeout", func(context.CancelFunc) func(context.Context) runner.Result {
			return func(ctx context.Context) runner.Result {
				<-ctx.Done()
				return runner.Result{Status: runner.StatusCancelled, Error: ctx.Err().Error()}
			}
		}, 20 * time.Millisecond, "timeout"},
		{"interrupted", func(cancel context.CancelFunc) func(context.Context) runner.Result {
			return func(context.Context) runner.Result {
				cancel()
				return runner.Result{Status: runner.StatusCancelled}
			}
		}, 0, "cancelled"},
		{"auth", func(context.CancelFunc) func(context.Context) runner.Result {
			return func(context.Context) runner.Result {
				return runner.Result{Status: runner.StatusAuth, Error: "401"}
			}
		}, 0, "auth"},
		{"error", func(context.CancelFunc) func(context.Context) runner.Result {
			return func(context.Context) runner.Result {
				return runner.Result{Status: runner.StatusError, Error: "crashed"}
			}
		}, 0, "error"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			done := impl(map[string]string{"hello.txt": "hello\n"})
			e := setup(t, "test -f hello.txt", runner.Script{
				runner.RoleImplementer: {done, done},
				runner.RoleVerifier:    {verdict("pass")},
			}, func(cfg *config.Config) {
				cfg.MaxAttempts = 1
				cfg.Runner.AttemptTimeout = config.Duration{Duration: c.timeout}
				if c.timeout == 0 {
					cfg.Runner.AttemptTimeout = config.Duration{Duration: testenv.HangLimit(t)}
				}
			})
			e.task(t, "t1")
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			e.p.Runner = prevNotesRunner{fake: e.fake, text: long, first: c.first(cancel), calls: new(int)}
			out, err := e.p.Run(ctx, "t1")
			if err != nil {
				t.Fatalf("first run: %v\n%s", err, e.out)
			}
			as, err := e.p.Store.Attempts(context.Background(), "t1")
			if err != nil || len(as) == 0 || as[0].Status != c.status {
				t.Fatalf("attempts = %+v, %v; want the first with status %s", as, err, c.status)
			}
			if c.timeout == 0 {
				if len(as) != 1 {
					t.Fatalf("attempts = %+v, want one in the first run", as)
				}
				out = e.run(t, "t1")
			}
			if out.Status != store.TaskVerified {
				t.Fatalf("outcome = %+v, want verified\n%s", out, e.out)
			}
			got := prevNotesSecondPrompt(t, e)
			want := prevNotesHeading + "\n" + long[len(long)-4096:] + "\n\n"
			if !strings.Contains(got, want) {
				t.Fatalf("second prompt lacks the last 4096 bytes of the notes:\n%s", got)
			}
		})
	}
}

func TestPrevNotesAbsentAfterVerifierRejection(t *testing.T) {
	t.Parallel()
	e := setup(t, "test -f hello.txt", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "hi\n"}),
			impl(map[string]string{"hello.txt": "hello\n"}),
		},
		runner.RoleVerifier: {verdict("fail", "does not say hello"), verdict("pass")},
	}, nil)
	e.task(t, "t1")
	e.p.Runner = prevNotesRunner{fake: e.fake, text: prevNotesText, calls: new(int)}
	if out := e.run(t, "t1"); out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	got := prevNotesSecondPrompt(t, e)
	if !strings.Contains(got, "does not say hello") {
		t.Fatalf("second prompt lacks the verifier's finding:\n%s", got)
	}
	if strings.Contains(got, prevNotesHeading) || strings.Contains(got, prevNotesText) {
		t.Fatalf("second prompt has notes of an attempt that returned a result:\n%s", got)
	}
}
