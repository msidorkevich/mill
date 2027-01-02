package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const codexWireModel = "gpt-5.5-codex"

// codexWireRoleRunner returns the codex runner newRunners built for role.
func codexWireRoleRunner(t *testing.T, r runner.Runner, role runner.Role) *runner.Codex {
	t.Helper()
	br, ok := r.(*runner.ByRole)
	if !ok {
		t.Fatalf("newRunners returned %T, want *runner.ByRole", r)
	}
	scoped, ok := br.Roles[role].(envScoped)
	if !ok {
		t.Fatalf("the %s runner is %T, want envScoped", role, br.Roles[role])
	}
	cx, ok := scoped.Runner.(*runner.Codex)
	if !ok {
		t.Fatalf("the %s runner wraps %T, want *runner.Codex", role, scoped.Runner)
	}
	return cx
}

func TestCodexRunnerIsBuiltForVerifierRoleWithConfiguredSettings(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Runner.Roles = map[string]string{"verifier": "codex"}
	cfg.Runner.Codex.Bin = "/opt/codex/bin/codex"
	cfg.Runner.Codex.Sandbox = "danger-full-access"
	dirs := []string{"/cache/go-build", "/cache/mod"}
	cfg.Runner.Codex.AddDirs = &dirs
	cfg.Prices = map[string]price.Rates{codexWireModel: {Input: 1, Output: 2}}

	r, allow, err := newRunners(cfg, project.Paths{Root: t.TempDir()}, host.NewExec())
	if err != nil {
		t.Fatal(err)
	}
	cx := codexWireRoleRunner(t, r, runner.RoleVerifier)
	if cx.Name() != "codex" {
		t.Errorf("Name() = %q, want codex", cx.Name())
	}
	if cx.Bin != cfg.Runner.Codex.Bin || cx.Sandbox != "danger-full-access" {
		t.Errorf("bin, sandbox = %q, %q; want %q, danger-full-access", cx.Bin, cx.Sandbox, cfg.Runner.Codex.Bin)
	}
	if !slices.Equal(cx.AddDirs, dirs) {
		t.Errorf("AddDirs = %q, want %q", cx.AddDirs, dirs)
	}
	if cx.Prices[codexWireModel] != (price.Rates{Input: 1, Output: 2}) {
		t.Errorf("Prices = %v, want the configured prices", cx.Prices)
	}
	if !slices.Contains(allow[runner.RoleVerifier], "OPENAI_API_KEY") {
		t.Errorf("verifier allow-list %q lacks OPENAI_API_KEY", allow[runner.RoleVerifier])
	}
	if slices.Contains(allow[runner.RoleImplementer], "OPENAI_API_KEY") {
		t.Errorf("the claude implementer's allow-list %q has codex's OPENAI_API_KEY", allow[runner.RoleImplementer])
	}
}

func TestCodexRunnerKindBuildsCodexForEveryRole(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Runner.Kind = "codex"
	none := []string{}
	cfg.Runner.Codex.AddDirs = &none
	r, _, err := newRunners(cfg, project.Paths{Root: t.TempDir()}, host.NewExec())
	if err != nil {
		t.Fatal(err)
	}
	for _, role := range config.RunnerRoles {
		cx := codexWireRoleRunner(t, r, runner.Role(role))
		if cx.Sandbox != "workspace-write" || len(cx.AddDirs) != 0 || cx.Bin != "codex" {
			t.Errorf("%s: sandbox %q, add_dirs %q, bin %q; want workspace-write, none, codex", role, cx.Sandbox, cx.AddDirs, cx.Bin)
		}
	}
}

func TestCodexAddDirsDefaultsToGoCachesWhenGoIsOnPath(t *testing.T) {
	t.Parallel()
	var ran string
	dirs, err := codexAddDirs(config.CodexConfig{},
		func(string) (string, error) { return "/usr/local/go/bin/go", nil },
		func(bin string) ([]byte, error) {
			ran = bin
			return []byte("/home/u/.cache/go-build\n\n/home/u/go/pkg/mod\n"), nil
		})
	if err != nil {
		t.Fatal(err)
	}
	if ran != "/usr/local/go/bin/go" {
		t.Errorf("go env ran %q, want the go found on PATH", ran)
	}
	if want := []string{"/home/u/.cache/go-build", "/home/u/go/pkg/mod"}; !slices.Equal(dirs, want) {
		t.Errorf("add_dirs = %q, want %q", dirs, want)
	}
}

func TestCodexAddDirsDefaultsToNoneWithoutGo(t *testing.T) {
	t.Parallel()
	dirs, err := codexAddDirs(config.CodexConfig{},
		func(string) (string, error) { return "", errors.New("not found") },
		func(string) ([]byte, error) { t.Fatal("go env ran without go on PATH"); return nil, nil })
	if err != nil || len(dirs) != 0 {
		t.Errorf("add_dirs = %q, %v; want none and no error", dirs, err)
	}
}

func TestCodexAddDirsFailingGoEnvNamesTheSetting(t *testing.T) {
	t.Parallel()
	_, err := codexAddDirs(config.CodexConfig{},
		func(string) (string, error) { return "/usr/bin/go", nil },
		func(string) ([]byte, error) { return nil, errors.New("exit status 1") })
	if err == nil || !strings.Contains(err.Error(), "runner.codex.add_dirs") || !strings.Contains(err.Error(), "go env") {
		t.Errorf("err = %v, want a go env failure naming runner.codex.add_dirs", err)
	}
}

func TestCodexAddDirsExplicitListIsUsedAsIs(t *testing.T) {
	t.Parallel()
	explicit := []string{"/a", "/b"}
	noGo := func(string) (string, error) { t.Fatal("looked up go despite an explicit list"); return "", nil }
	dirs, err := codexAddDirs(config.CodexConfig{AddDirs: &explicit}, noGo, nil)
	if err != nil || !slices.Equal(dirs, explicit) {
		t.Errorf("add_dirs = %q, %v; want %q", dirs, err, explicit)
	}
	empty := []string{}
	dirs, err = codexAddDirs(config.CodexConfig{AddDirs: &empty}, noGo, nil)
	if err != nil || len(dirs) != 0 {
		t.Errorf("add_dirs = %q, %v; want none", dirs, err)
	}
}

func TestCodexEnvAllowIncludesOpenAIAndCodexVariables(t *testing.T) {
	t.Parallel()
	allow := codexEnvAllow([]string{"CODEX_SANDBOX_NETWORK=1", "CODEX_HOME=/x", "OPENCODE_CONFIG=/y", "PATH=/bin"})
	for _, k := range []string{"OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_HOME", "CODEX_SANDBOX_NETWORK"} {
		if !slices.Contains(allow, k) {
			t.Errorf("allow-list lacks %s: %q", k, allow)
		}
	}
	for _, k := range runner.ClaudeEnvAllow {
		if !slices.Contains(allow, k) {
			t.Errorf("allow-list lacks claude's %s", k)
		}
	}
	for _, k := range []string{"OPENCODE_CONFIG", "GEMINI_API_KEY", "OPENROUTER_API_KEY"} {
		if slices.Contains(allow, k) {
			t.Errorf("allow-list has %s, which codex does not read", k)
		}
	}
	if n := strings.Count(strings.Join(allow, " ")+" ", "CODEX_HOME "); n != 1 {
		t.Errorf("CODEX_HOME appears %d times, want once: %q", n, allow)
	}
}

// codexWireFakeCodex writes a codex executable that records its arguments in argsFile,
// appends a line to a.txt in its working directory and prints a codex exec event stream
// whose final message is an implementer answer.
func codexWireFakeCodex(t *testing.T, argsFile string) string {
	t.Helper()
	stream := `{"type":"thread.started","thread_id":"t1"}
{"type":"turn.started"}
{"type":"item.completed","item":{"id":"item_0","type":"agent_message","text":"{\"summary\":\"appended world\",\"files_changed\":[\"a.txt\"],\"notes\":\"\",\"needs_decision\":false}"}}
{"type":"turn.completed","usage":{"input_tokens":1000,"cached_input_tokens":0,"output_tokens":100}}
`
	dir := t.TempDir()
	fp := filepath.Join(dir, "stream.jsonl")
	if err := os.WriteFile(fp, []byte(stream), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "codex")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\n"+
		"printf '%s\\n' \"$@\" > "+testenv.Quote(argsFile)+"\n"+
		"echo world >> a.txt\n"+
		"cat "+testenv.Quote(fp)+"\n"))
	return bin
}

func TestCodexImplementerRunsEndToEndOnItsCodexModel(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	argsFile := filepath.Join(t.TempDir(), "codex-args")
	addDir := t.TempDir()
	cfg := `check_cmd = "true"
max_attempts = 3
worktree_root = "` + t.TempDir() + `"
[host]
kind = "exec"
[runner]
kind = "fake"
fake_script = "script.json"
[runner.roles]
implementer = "codex"
[runner.codex]
codex_bin = "` + codexWireFakeCodex(t, argsFile) + `"
add_dirs = ["` + addDir + `"]
[runner.codex.models]
implementer = "` + codexWireModel + `"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `{"verifier": [` + rprVerdict("pass") + `]}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rprPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	poll := time.Millisecond
	if rr := runEnv(t, root, Env{SchedulerPoll: poll, TaskRunPoll: poll}, "run", "g1"); rr.code != ExitOK {
		t.Fatalf("run: %+v", rr)
	}

	v := modelsE2EShowTask(t, root, "g1/edit")
	if v.Task.Status != store.TaskVerified {
		t.Fatalf("g1/edit status = %q, want %q; attempts %+v", v.Task.Status, store.TaskVerified, v.Attempts)
	}
	modelsE2EWantModel(t, v, "g1/edit", store.RoleImplementer, 1, codexWireModel, "codex model for implementer")
	modelsE2EWantModel(t, v, "g1/edit", "verifier", 1, "sonnet", "verifier floor sonnet (implementer on codex)")

	raw, err := os.ReadFile(argsFile)
	if err != nil {
		t.Fatalf("the fake codex did not run: %v", err)
	}
	args := strings.Split(strings.TrimSpace(string(raw)), "\n")
	for _, pair := range [][2]string{{"-m", codexWireModel}, {"--add-dir", addDir}, {"--sandbox", "workspace-write"}} {
		i := slices.Index(args, pair[0])
		if i < 0 || i+1 >= len(args) || args[i+1] != pair[1] {
			t.Errorf("codex args lack %s %s: %q", pair[0], pair[1], args)
		}
	}

	r := run(t, root, nil, "task", "show", "g1/edit")
	if r.code != ExitOK {
		t.Fatalf("task show: %+v", r)
	}
	if !strings.Contains(r.stdout, codexWireModel) {
		t.Errorf("task show does not name the codex model:\n%s", r.stdout)
	}
}

func TestCodexPlannerModelIsItsCodexModel(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Runner.Roles = map[string]string{"planner": "codex"}
	cfg.Runner.Codex.Models = map[string]string{"planner": codexWireModel}
	if m, why := plannerModel(cfg); m != codexWireModel || why != "codex model for planner" {
		t.Errorf("plannerModel = %q, %q; want %q, codex model for planner", m, why, codexWireModel)
	}
}

func TestCodexNextImplementerModelIsItsCodexModel(t *testing.T) {
	t.Parallel()
	cfg := config.Default()
	cfg.Runner.Roles = map[string]string{"implementer": "codex"}
	cfg.Runner.Codex.Models = map[string]string{"implementer": codexWireModel}
	task := store.Task{ID: "g1/x", Size: "M", Complexity: "high", Model: "claude-opus-5-5"}
	m, why, err := nextImplementerModel(cfg, task, nil, nil)
	if err != nil || m != codexWireModel || why != "codex model for implementer" {
		t.Errorf("nextImplementerModel = %q, %q, %v; want %q, codex model for implementer", m, why, err, codexWireModel)
	}
}
