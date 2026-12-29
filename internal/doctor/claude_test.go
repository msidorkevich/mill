package doctor

import (
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
)

// clcheckOpts fakes claude: found lists the binaries LookPath finds; ran records the
// binaries Output ran.
func clcheckOpts(found map[string]string, ran *[]string) Options {
	return Options{
		LookPath: func(name string) (string, error) {
			if p, ok := found[name]; ok {
				return p, nil
			}
			return "", errors.New("not found")
		},
		Output: func(name string, args ...string) (string, error) {
			*ran = append(*ran, name+" "+strings.Join(args, " "))
			return "1.2.3 (Claude Code)\n", nil
		},
	}
}

func clcheckCfg(kind string, roles map[string]string, bin string) config.Config {
	var cfg config.Config
	cfg.Runner.Kind = kind
	cfg.Runner.Roles = roles
	cfg.Runner.ClaudeBin = bin
	return cfg
}

func TestClaudeCheckRunsForRoleOverriddenToClaude(t *testing.T) {
	t.Parallel()
	var ran []string
	opts := clcheckOpts(map[string]string{"claude": "/usr/bin/claude"}, &ran)
	cfg := clcheckCfg("codex", map[string]string{"verifier": "claude"}, "claude")
	checks := checkClaude(opts, cfg)
	if len(checks) != 1 || checks[0].Status != OK {
		t.Fatalf("checks = %+v, want one ok", checks)
	}
	d := checks[0].Detail
	if !strings.Contains(d, "/usr/bin/claude") || !strings.Contains(d, "1.2.3") || !strings.Contains(d, "verifier") || strings.Contains(d, "implementer") {
		t.Fatalf("detail = %q", d)
	}
	if len(ran) != 1 || ran[0] != "claude --version" {
		t.Fatalf("ran = %v", ran)
	}
}

func TestClaudeCheckSkippedWhenNoRoleUsesClaude(t *testing.T) {
	t.Parallel()
	var ran []string
	cfg := clcheckCfg("codex", nil, "claude")
	if checks := checkClaude(clcheckOpts(nil, &ran), cfg); len(checks) != 0 || len(ran) != 0 {
		t.Fatalf("checks = %+v, ran = %v, want none", checks, ran)
	}
}

func TestClaudeCheckUsesConfiguredBin(t *testing.T) {
	t.Parallel()
	var ran []string
	opts := clcheckOpts(map[string]string{"/opt/cc/claude-x": "/opt/cc/claude-x"}, &ran)
	checks := checkClaude(opts, clcheckCfg("claude", nil, "/opt/cc/claude-x"))
	if len(checks) != 1 || checks[0].Status != OK || !strings.Contains(checks[0].Detail, "/opt/cc/claude-x") {
		t.Fatalf("checks = %+v", checks)
	}
	if len(ran) != 1 || ran[0] != "/opt/cc/claude-x --version" {
		t.Fatalf("ran = %v, want the configured binary", ran)
	}
}

func TestClaudeCheckFailsWhenBinMissing(t *testing.T) {
	t.Parallel()
	var ran []string
	// plain "claude" is on PATH, but the configured binary is not.
	opts := clcheckOpts(map[string]string{"claude": "/usr/bin/claude"}, &ran)
	checks := checkClaude(opts, clcheckCfg("claude", map[string]string{"implementer": "claude"}, "claude-missing"))
	if len(checks) != 1 || checks[0].Status != Fail {
		t.Fatalf("checks = %+v, want one fail", checks)
	}
	d := checks[0].Detail
	if !strings.Contains(d, "runner.claude_bin") || !strings.Contains(d, "claude-missing") || !strings.Contains(d, "implementer") || !strings.Contains(d, "install claude") {
		t.Fatalf("detail = %q", d)
	}
	if len(ran) != 0 {
		t.Fatalf("ran = %v, want none", ran)
	}
}
