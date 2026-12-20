package hook_test

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestRerunEventRunsStatusHookWithPublishedHead(t *testing.T) {
	t.Parallel()
	e := stack(t)
	pub := e.publish(t, "g1/a")
	d, _ := e.build(t, "g1/a", hook.EventRerun, "")

	dir := t.TempDir()
	cfg := e.opts.Cfg
	cfg.HookTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	cfg.Status = "echo \"$MILL_HOOK_EVENT\" > '" + filepath.Join(dir, "event") + "'; cat > '" + filepath.Join(dir, "stdin") + "'"
	var stderr bytes.Buffer
	r := hook.Runner{Store: e.opts.Store, Cfg: cfg, Root: e.opts.Paths.Root, Stderr: &stderr}
	res, err := r.Run(context.Background(), hook.EventRerun, d.GoalID, "g1/a", d)
	if err != nil {
		t.Fatal(err)
	}
	if res.Skipped || res.Failed() {
		t.Fatalf("result = %+v, stderr %q; want a successful run", res, stderr.String())
	}
	event, err := os.ReadFile(filepath.Join(dir, "event"))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(event)); got != "rerun" {
		t.Errorf("MILL_HOOK_EVENT = %q, want rerun", got)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "stdin"))
	if err != nil {
		t.Fatal(err)
	}
	var got hook.Document
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatalf("stdin is not a hook document: %v: %s", err, raw)
	}
	if got.Event != "rerun" || got.HeadSHA != pub.SHA || got.ReviewBranch != d.ReviewBranch || got.ReviewBranch == "" {
		t.Errorf("stdin = event %q head_sha %q review_branch %q, want rerun, %q, %q",
			got.Event, got.HeadSHA, got.ReviewBranch, pub.SHA, d.ReviewBranch)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", stderr.String())
	}
}

func TestRerunEventFailureNamesStatusHook(t *testing.T) {
	t.Parallel()
	e := stack(t)
	e.publish(t, "g1/a")
	d, _ := e.build(t, "g1/a", hook.EventRerun, "")
	cfg := e.opts.Cfg
	cfg.HookTimeout = config.Duration{Duration: testenv.HangLimit(t)}
	cfg.Status = "echo 'no failed workflow run' >&2; exit 1"
	var stderr bytes.Buffer
	r := hook.Runner{Store: e.opts.Store, Cfg: cfg, Root: e.opts.Paths.Root, Stderr: &stderr}
	res, err := r.Run(context.Background(), hook.EventRerun, d.GoalID, "g1/a", d)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Failed() || res.ExitCode != 1 {
		t.Fatalf("result = %+v, want exit 1", res)
	}
	for _, want := range []string{"status hook (rerun)", "g1/a", "no failed workflow run"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
		}
	}
}
