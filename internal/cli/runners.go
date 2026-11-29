package cli

import (
	"context"
	"fmt"
	"os"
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

// newRunners builds the runner of every role from [runner]: kind for the default and each
// runner.roles override. It is the only place mill builds runners. The returned runner
// dispatches on Request.Role; envAllow holds the extra variables each role's runner may
// receive (claude's list for claude, opencode's for opencode, none for fake).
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
