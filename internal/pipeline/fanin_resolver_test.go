package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

const firConflicted = "<<<<<<< HEAD\nhi\n=======\nhello\n>>>>>>> task\n"

// firStop writes a conflicted hello.txt into a new worktree directory and returns both.
func firStop(t *testing.T) (string, fanin.Stop) {
	t.Helper()
	wt := t.TempDir()
	if err := os.WriteFile(filepath.Join(wt, "hello.txt"), []byte(firConflicted), 0o644); err != nil {
		t.Fatal(err)
	}
	return wt, fanin.Stop{Step: "merging a", Onto: "main", Files: []string{"hello.txt"}}
}

func TestFanInResolverResolvesStopAndRecordsOrigin(t *testing.T) {
	t.Parallel()
	step := resolved()
	step.Files = map[string]string{"hello.txt": "hi and hello\n"}
	e := setup(t, "true", runner.Script{runner.RoleResolver: {step}}, nil)
	e.task(t, "keep")
	wt, stop := firStop(t)
	tk, err := e.p.Store.GetTask(context.Background(), "keep")
	if err != nil {
		t.Fatal(err)
	}

	if err := e.p.FanInResolver(tk, wt, nil, store.OriginKeepResolve)(context.Background(), stop); err != nil {
		t.Fatalf("resolver: %v\n%s", err, e.out)
	}
	data, err := os.ReadFile(filepath.Join(wt, "hello.txt"))
	if err != nil || strings.Contains(string(data), "<<<<<<<") || string(data) != "hi and hello\n" {
		t.Fatalf("hello.txt = %q, %v", data, err)
	}
	originWantAll(t, e, "keep", 1, store.OriginKeepResolve)
}

func TestFanInResolverMarkersLeftNamesStepAndFiles(t *testing.T) {
	t.Parallel()
	// The resolver answers but edits nothing: the markers stay.
	e := setup(t, "true", runner.Script{runner.RoleResolver: {{Output: json.RawMessage(`{"summary":"gave up","resolved":[]}`)}}}, nil)
	e.task(t, "keep")
	wt, stop := firStop(t)
	tk, err := e.p.Store.GetTask(context.Background(), "keep")
	if err != nil {
		t.Fatal(err)
	}

	err = e.p.FanInResolver(tk, wt, nil, store.OriginResolve)(context.Background(), stop)
	if err == nil {
		t.Fatal("resolver succeeded with markers left")
	}
	for _, want := range []string{"merging a", "hello.txt", "conflict markers"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	originWantAll(t, e, "keep", 1, store.OriginResolve)
}

func TestFanInResolverStoppedResolverNamesStepAndFiles(t *testing.T) {
	t.Parallel()
	// The task budget cannot cover another attempt, so the resolver stops before running.
	e := setup(t, "true", runner.Script{runner.RoleResolver: {resolved()}}, func(c *config.Config) {
		c.Budget.Attempt = budget.Limits{USD: 0.5}
		c.Budget.Size = nil
		c.Budget.Task = budget.Limits{USD: 0.1}
	})
	e.task(t, "keep")
	wt, stop := firStop(t)
	tk, err := e.p.Store.GetTask(context.Background(), "keep")
	if err != nil {
		t.Fatal(err)
	}

	err = e.p.FanInResolver(tk, wt, nil, store.OriginResolve)(context.Background(), stop)
	if err == nil {
		t.Fatal("resolver succeeded though it stopped")
	}
	for _, want := range []string{"merging a", "hello.txt", "stopped"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if n := len(e.fake.Calls()); n != 0 {
		t.Errorf("resolver agent ran %d times, want 0", n)
	}
	data, err := os.ReadFile(filepath.Join(wt, "hello.txt"))
	if err != nil || string(data) != firConflicted {
		t.Errorf("hello.txt = %q, %v; want it untouched", data, err)
	}
}

func TestFanInResolverAgentErrorNamesStepAndFiles(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{runner.RoleResolver: {{Error: "agent crashed"}}}, nil)
	e.task(t, "keep")
	wt, stop := firStop(t)
	tk, err := e.p.Store.GetTask(context.Background(), "keep")
	if err != nil {
		t.Fatal(err)
	}

	err = e.p.FanInResolver(tk, wt, nil, store.OriginResolve)(context.Background(), stop)
	if err == nil {
		t.Fatal("resolver succeeded though the agent failed")
	}
	for _, want := range []string{"merging a", "hello.txt", "agent crashed"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
}
