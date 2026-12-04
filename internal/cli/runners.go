package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner"
)

// opencodeProviderEnv lists the provider key variables opencode reads for the providers it
// supports, on top of runner.ClaudeEnvAllow (which covers Anthropic, Bedrock and Vertex).
var opencodeProviderEnv = []string{
	"OPENAI_API_KEY", "OPENAI_BASE_URL", "AZURE_API_KEY", "AZURE_RESOURCE_NAME",
	"GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY", "GOOGLE_APPLICATION_CREDENTIALS",
	"GOOGLE_CLOUD_PROJECT", "VERTEX_LOCATION", "AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY",
	"AWS_SESSION_TOKEN", "AWS_BEARER_TOKEN_BEDROCK", "OPENROUTER_API_KEY", "GROQ_API_KEY",
	"DEEPSEEK_API_KEY", "MISTRAL_API_KEY", "XAI_API_KEY", "TOGETHER_API_KEY", "FIREWORKS_API_KEY",
	"CEREBRAS_API_KEY", "MOONSHOT_API_KEY", "ZHIPU_API_KEY", "GITHUB_TOKEN", "XDG_CONFIG_HOME",
	"XDG_DATA_HOME", "XDG_CACHE_HOME", "XDG_STATE_HOME",
}

// opencodeEnvAllow is the opencode runner's allow-list: claude's list, every OPENCODE_*
// variable set in environ and the provider key variables.
func opencodeEnvAllow(environ []string) []string {
	out := append(append([]string{}, runner.ClaudeEnvAllow...), opencodeProviderEnv...)
	for _, kv := range environ {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "OPENCODE_") {
			out = append(out, k)
		}
	}
	return out
}

// codexEnvAllow is the codex runner's allow-list: claude's list, the OpenAI key and base URL,
// CODEX_HOME and every CODEX_* variable set in environ.
func codexEnvAllow(environ []string) []string {
	out := append(append([]string{}, runner.ClaudeEnvAllow...), "OPENAI_API_KEY", "OPENAI_BASE_URL", "CODEX_HOME")
	for _, kv := range environ {
		if k, _, ok := strings.Cut(kv, "="); ok && strings.HasPrefix(k, "CODEX_") && k != "CODEX_HOME" {
			out = append(out, k)
		}
	}
	return out
}

// codexAddDirs resolves runner.codex.add_dirs: an explicit list as is; when unset, the Go
// build and module caches (`go env GOCACHE GOMODCACHE`) when go is on PATH, else none.
// lookPath finds go and goEnv runs `go env GOCACHE GOMODCACHE` with the found binary.
func codexAddDirs(c config.CodexConfig, lookPath func(string) (string, error), goEnv func(bin string) ([]byte, error)) ([]string, error) {
	if dirs, ok := c.AddDirsSet(); ok {
		return dirs, nil
	}
	bin, err := lookPath("go")
	if err != nil {
		return nil, nil
	}
	out, err := goEnv(bin)
	if err != nil {
		return nil, fmt.Errorf("resolve the codex add_dirs default: `%s env GOCACHE GOMODCACHE` failed: %w; set runner.codex.add_dirs to the directories codex may write besides the worktree (or [] for none)", bin, err)
	}
	var dirs []string
	for _, line := range strings.Split(string(out), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			dirs = append(dirs, line)
		}
	}
	return dirs, nil
}

// goEnvCaches runs `bin env GOCACHE GOMODCACHE` and returns its output.
func goEnvCaches(bin string) ([]byte, error) {
	out, err := exec.Command(bin, "env", "GOCACHE", "GOMODCACHE").Output()
	if ee, ok := err.(*exec.ExitError); ok && len(ee.Stderr) > 0 {
		return nil, fmt.Errorf("%w: %s", err, strings.TrimSpace(string(ee.Stderr)))
	}
	return out, err
}

// newRunners builds the runner of every role from [runner]: kind for the default and each
// runner.roles override. It is the only place mill builds runners. The returned runner
// dispatches on Request.Role; envAllow holds the extra variables each role's runner may
// receive (claude's list for claude, opencode's for opencode, codex's for codex, none for
// fake).
func newRunners(cfg config.Config, paths project.Paths, h host.Host) (runner.Runner, map[runner.Role][]string, error) {
	environ := os.Environ()
	type built struct {
		r     runner.Runner
		allow []string
	}
	kinds := map[string]built{}
	build := func(kind string) (built, error) {
		if b, ok := kinds[kind]; ok {
			return b, nil
		}
		var b built
		switch kind {
		case "claude":
			cl := runner.NewClaude(cfg.Runner.ClaudeBin, h)
			cl.Prices = cfg.Prices
			cl.APITimeout = cfg.Runner.APITimeout.Duration
			b = built{cl, runner.ClaudeEnvAllow}
		case "opencode":
			oc := runner.NewOpencode(cfg.Runner.Opencode.Bin, h)
			oc.Prices = cfg.Prices
			oc.DataDir = cfg.Runner.Opencode.DataDir
			b = built{oc, opencodeEnvAllow(environ)}
		case "codex":
			dirs, err := codexAddDirs(cfg.Runner.Codex, exec.LookPath, goEnvCaches)
			if err != nil {
				return built{}, err
			}
			cx := runner.NewCodex(cfg.Runner.Codex.Bin, h)
			cx.Prices = cfg.Prices
			cx.Sandbox = cfg.Runner.Codex.Sandbox
			cx.AddDirs = dirs
			b = built{cx, codexEnvAllow(environ)}
		case "fake":
			sp := cfg.Runner.FakeScript
			if !filepath.IsAbs(sp) {
				sp = filepath.Join(paths.Root, sp)
			}
			script, err := runner.LoadFakeScript(sp)
			if err != nil {
				return built{}, err
			}
			b = built{r: runner.NewFake(script)}
		default:
			return built{}, fmt.Errorf("unknown runner kind %q: set runner.kind and runner.roles to one of %v", kind, config.RunnerKinds)
		}
		kinds[kind] = b
		return b, nil
	}

	def, err := build(cfg.Runner.Kind)
	if err != nil {
		return nil, nil, err
	}
	// Each runner gets only its own variables, even though the pipeline passes the union.
	base := append(append([]string{}, host.DefaultEnvAllow...), cfg.EnvAllow...)
	scope := func(b built) runner.Runner {
		return envScoped{Runner: b.r, allow: append(append([]string{}, base...), b.allow...)}
	}
	br := &runner.ByRole{Default: scope(def), Roles: map[runner.Role]runner.Runner{}}
	allow := map[runner.Role][]string{}
	for _, role := range config.RunnerRoles {
		b, err := build(cfg.Runner.KindFor(role))
		if err != nil {
			return nil, nil, err
		}
		br.Roles[runner.Role(role)] = scope(b)
		allow[runner.Role(role)] = b.allow
	}
	return br, allow, nil
}

// unionEnvAllow merges the allow-lists of every role, without duplicates.
func unionEnvAllow(allow map[runner.Role][]string) []string {
	var out []string
	seen := map[string]bool{}
	for _, role := range config.RunnerRoles {
		for _, k := range allow[runner.Role(role)] {
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out
}

// envScoped narrows each request's environment to the variables its runner may receive.
type envScoped struct {
	runner.Runner
	allow []string
}

func (e envScoped) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	if req.Env != nil {
		req.Env = host.AllowEnv(req.Env, e.allow)
	}
	return e.Runner.Run(ctx, req)
}
