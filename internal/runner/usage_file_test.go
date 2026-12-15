package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/runner/testdata"
)

// liveUsage feeds every line of the fixture to handle, as the live runner does, and
// returns the usage handle reports at the end.
func liveUsage(t *testing.T, path string, handle func(line []byte) budget.Usage) budget.Usage {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var u budget.Usage
	for _, line := range strings.Split(string(b), "\n") {
		if strings.TrimSpace(line) != "" {
			u = handle([]byte(line))
		}
	}
	return u
}

func TestUsageFromCodexStreamMatchesLiveHandler(t *testing.T) {
	path := testdata.Copy(t, "codex/exec-with-schema.jsonl")
	u, model, finished, err := UsageFromCodexStream(path)
	if err != nil {
		t.Fatal(err)
	}
	if u == (budget.Usage{}) {
		t.Fatal("usage is zero; want the stream's turn usage")
	}
	s := &codexStream{}
	want := liveUsage(t, path, func(line []byte) budget.Usage { s.Handle(line); return s.Usage })
	if u != want {
		t.Fatalf("usage = %+v, want %+v (live handler)", u, want)
	}
	if model != "" || finished {
		t.Fatalf("model, finished = %q, %v; want \"\", false (codex reports no cost)", model, finished)
	}
}

func TestUsageFromOpencodeStreamMatchesLiveHandler(t *testing.T) {
	path := testdata.Copy(t, "opencode/v2.4.1-edit.jsonl")
	u, _, finished, err := UsageFromOpencodeStream(path)
	if err != nil {
		t.Fatal(err)
	}
	if u == (budget.Usage{}) {
		t.Fatal("usage is zero; want the stream's step usage")
	}
	s := &opencodeStream{}
	want := liveUsage(t, path, func(line []byte) budget.Usage { s.Handle(line); return s.Usage })
	if u != want {
		t.Fatalf("usage = %+v, want %+v (live handler)", u, want)
	}
	if finished != s.CostReported {
		t.Fatalf("finished = %v, want %v (cost reported by the stream)", finished, s.CostReported)
	}
}

func TestUsageFromStreamFileMissingFails(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "gone.jsonl")
	if _, _, _, err := UsageFromCodexStream(missing); err == nil {
		t.Fatal("codex: want an error for a missing file")
	}
	if _, _, _, err := UsageFromOpencodeStream(missing); err == nil {
		t.Fatal("opencode: want an error for a missing file")
	}
}
