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

// TestOpencodeLive runs the real opencode binary with a one-line prompt. It costs money, so it
// runs only when MILL_OPENCODE_LIVE=1; MILL_OPENCODE_BIN picks the binary (default opencode on
// PATH) and MILL_OPENCODE_MODEL the model (default opencode/glm-5.3, never a flash model).
func TestOpencodeLive(t *testing.T) {
	if os.Getenv("MILL_OPENCODE_LIVE") != "1" {
		t.Skip("set MILL_OPENCODE_LIVE=1 to run the real opencode binary")
	}
	bin := os.Getenv("MILL_OPENCODE_BIN")
	if bin == "" {
		var err error
		if bin, err = exec.LookPath("opencode"); err != nil {
			t.Fatalf("MILL_OPENCODE_LIVE=1 but opencode is not on PATH and MILL_OPENCODE_BIN is not set: %v", err)
		}
	}
	model := os.Getenv("MILL_OPENCODE_MODEL")
	if model == "" {
		model = "opencode/glm-5.3"
	}
	dir := t.TempDir()
	req := Request{
		Role:   RoleImplementer,
		Prompt: "Reply with the word pong.",
		Dir:    dir,
		LogDir: t.TempDir(),
		TmpDir: filepath.Join(t.TempDir(), "tmp"),
		Env:    host.WorkerEnv("XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME"),
		Model:  model,
		Schema: json.RawMessage(`{"type":"object","required":["word"],"properties":{"word":{"type":"string"}}}`),
		Tools:  []string{"Read"},
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	res, err := NewOpencode(bin, host.NewExec()).Run(ctx, req)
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
