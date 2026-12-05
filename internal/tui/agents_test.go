package tui

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/store"
)

const streamLine = `{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"file_path":"/x/main.go"}}]}}` + "\n"

// startRunning starts an implementer attempt on g1/b, 65s before the fixed clock.
func startRunning(t *testing.T, s *store.Store, estimated bool) {
	t.Helper()
	ctx := context.Background()
	id, err := s.StartAttempt(ctx, "g1/b", 2, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	log := filepath.Join(t.TempDir(), "stream.jsonl")
	if err := os.WriteFile(log, []byte(streamLine), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := s.SetAttemptProcess(ctx, id, 1, "claude", log); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateAttemptUsage(ctx, id, budget.Usage{InputTokens: 1000, OutputTokens: 234, CostUSD: 1.5}, estimated); err != nil {
		t.Fatal(err)
	}
}

func TestFmtElapsedHours(t *testing.T) {
	t.Parallel()
	if got := fmtElapsed(time.Hour + 2*time.Minute + 3*time.Second); got != "1h02m03s" {
		t.Errorf("fmtElapsed = %q", got)
	}
}
