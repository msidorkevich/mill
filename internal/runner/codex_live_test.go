package runner

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/host"
)

// TestCodexLive runs the real codex binary with a one-line prompt in a temporary git repo. It
// costs money, so it runs only when MILL_CODEX_LIVE=1; MILL_CODEX_BIN picks the binary
// (default codex on PATH) and MILL_CODEX_MODEL the model (default gpt-5.6-luna).
func TestCodexLive(t *testing.T) {
	if os.Getenv("MILL_CODEX_LIVE") != "1" {
		t.Skip("set MILL_CODEX_LIVE=1 to run the real codex binary")
	}
	bin := os.Getenv("MILL_CODEX_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("codex"); err != nil {
			t.Fatalf("MILL_CODEX_LIVE=1 but codex is not on PATH and MILL_CODEX_BIN is not set: %v", err)
		}
	}
	model := os.Getenv("MILL_CODEX_MODEL")
	if model == "" {
		model = "gpt-5.6-luna"
	}
	dir := t.TempDir()
	if out, err := exec.Command("git", "-C", dir, "init", "-q").CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	req := Request{
		Role:   RoleImplementer,
		Prompt: "Reply with the word pong.",
		Dir:    dir,
		LogDir: t.TempDir(),
		TmpDir: filepath.Join(t.TempDir(), "tmp"),
		Env:    host.WorkerEnv("CODEX_HOME", "OPENAI_API_KEY"),
		Model:  model,
		Schema: json.RawMessage(`{"type":"object","required":["word"],"properties":{"word":{"type":"string"}},"additionalProperties":false}`),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := NewCodex(bin, host.NewExec()).Run(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != StatusOK {
		t.Fatalf("result = %+v (raw stream %s)", res, res.RawPath)
	}
	if res.Usage.Tokens(budget.CountAll) == 0 {
		t.Fatalf("no usage reported: %+v", res)
	}
	t.Logf("output %s, usage %+v, warnings %q", res.Output, res.Usage, res.Warnings)
}
