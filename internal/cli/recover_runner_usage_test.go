package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// rruCopyStream copies a runner testdata stream into dir and returns the copy's path.
func rruCopyStream(t *testing.T, dir, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "runner", "testdata", rel))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, filepath.Base(rel))
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// rruRecover starts a running attempt of task t1 recorded as run by runnerName (none when
// empty) with its raw stream at stream, runs the cli recovery path and returns the abandoned
// attempt.
func rruRecover(t *testing.T, runnerName, rel string) (store.Attempt, string) {
	t.Helper()
	ctx := context.Background()
	s, id := recoverStore(t)
	stream := rruCopyStream(t, t.TempDir(), rel)
	if err := s.SetAttemptModel(ctx, id, "test-model", "test"); err != nil {
		t.Fatal(err)
	}
	if runnerName != "" {
		if err := s.SetAttemptRunner(ctx, id, runnerName); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetAttemptProcess(ctx, id, 0, runnerName, stream); err != nil {
		t.Fatal(err)
	}
	prices := map[string]price.Rates{"test-model": {Input: 1000}}
	var out bytes.Buffer
	usage, err := interruptedUsage(ctx, &out, s, prices)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.RecoverInterrupted(ctx, usage); err != nil {
		t.Fatal(err)
	}
	atts, err := s.Attempts(ctx, "t1")
	if err != nil || len(atts) != 1 {
		t.Fatalf("attempts = %+v, %v", atts, err)
	}
	if atts[0].Status != store.AttemptAbandoned {
		t.Fatalf("status = %s, want %s", atts[0].Status, store.AttemptAbandoned)
	}
	return atts[0], stream
}

// rruTokens is u without its cost.
func rruTokens(u budget.Usage) budget.Usage {
	u.CostUSD = 0
	return u
}

func TestRecoverCodexAttemptUsesCodexParser(t *testing.T) {
	t.Parallel()
	a, stream := rruRecover(t, "codex", "codex/exec-with-schema.jsonl")
	want, _, _, err := runner.UsageFromCodexStream(stream)
	if err != nil {
		t.Fatal(err)
	}
	if want == (budget.Usage{}) {
		t.Fatal("codex fixture reports no usage")
	}
	if rruTokens(a.Usage) != rruTokens(want) {
		t.Fatalf("recovered usage = %+v, want %+v", a.Usage, want)
	}
	// codex reports no cost: it is estimated from the attempt's model.
	if a.Usage.CostUSD <= 0 || !a.CostEstimated {
		t.Fatalf("cost = %v estimated=%v; want an estimated cost", a.Usage.CostUSD, a.CostEstimated)
	}
}

func TestRecoverOpencodeAttemptUsesOpencodeParser(t *testing.T) {
	t.Parallel()
	a, stream := rruRecover(t, "opencode", "opencode/v2.4.1-edit.jsonl")
	want, _, _, err := runner.UsageFromOpencodeStream(stream)
	if err != nil {
		t.Fatal(err)
	}
	if want == (budget.Usage{}) {
		t.Fatal("opencode fixture reports no usage")
	}
	if rruTokens(a.Usage) != rruTokens(want) {
		t.Fatalf("recovered usage = %+v, want %+v", a.Usage, want)
	}
}

func TestRecoverUnknownRunnerUsesClaudeParser(t *testing.T) {
	t.Parallel()
	// The claude parser finds no usage in a codex stream, so an attempt with no recorded
	// runner recovers nothing from it.
	a, _ := rruRecover(t, "", "codex/exec-with-schema.jsonl")
	if a.Runner != "" {
		t.Fatalf("runner = %q, want unknown", a.Runner)
	}
	if a.Usage != (budget.Usage{}) {
		t.Fatalf("recovered usage = %+v, want zero (claude parser)", a.Usage)
	}
}
