package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestOpencodeRunnerGetsXDGDirectoriesFromConfiguredDataDir(t *testing.T) {
	t.Parallel()
	fixture, err := filepath.Abs(filepath.Join("..", "runner", "testdata", "opencode", "v2.4.1-edit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode")
	envFile := filepath.Join(dir, "run-env")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\n"+
		`if [ "$1" = --version ]; then echo 2.4.1; exit 0; fi`+"\n"+
		"env > "+testenv.Quote(envFile)+"\n"+
		"cat "+testenv.Quote(fixture)+"\n"))

	dataDir := filepath.Join(t.TempDir(), "oc")
	cfg := config.Default()
	cfg.Runner.Kind = "opencode"
	cfg.Runner.Opencode.Bin = bin
	cfg.Runner.Opencode.DataDir = dataDir
	r, _, err := newRunners(cfg, project.Paths{Root: t.TempDir()}, host.NewExec())
	if err != nil {
		t.Fatal(err)
	}

	req := runner.Request{
		Role:   runner.RoleImplementer,
		Prompt: "do the thing",
		Model:  "opencode/glm-5.3",
		Tools:  []string{"Read", "Edit", "Bash"},
		Dir:    t.TempDir(),
		LogDir: t.TempDir(),
		TmpDir: filepath.Join(t.TempDir(), "worktrees", ".tmp", "task", "a1-implementer"),
		Env: append(host.WorkerEnv(), "XDG_DATA_HOME=/inherited/data", "XDG_CONFIG_HOME=/inherited/config",
			"XDG_STATE_HOME=/inherited/state", "XDG_CACHE_HOME=/inherited/cache"),
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := r.Run(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	if res.Status != runner.StatusOK {
		t.Fatalf("result = %+v", res)
	}

	b, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("fake opencode did not dump its environment: %v", err)
	}
	env := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			env[k] = v
		}
	}
	for k, sub := range map[string]string{
		"XDG_DATA_HOME": "data", "XDG_CONFIG_HOME": "config", "XDG_STATE_HOME": "state", "XDG_CACHE_HOME": "cache",
	} {
		if want := filepath.Join(dataDir, sub); env[k] != want {
			t.Errorf("%s = %q, want %q", k, env[k], want)
		}
	}
}
