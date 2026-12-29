package doctor

import (
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
)

// checkClaude checks the claude install named by runner.claude_bin when the default kind or
// any role runs on claude, and returns no checks otherwise. It runs no model: only
// --version, because a login check would spend tokens.
func checkClaude(opts Options, cfg config.Config) []Check {
	var roles []string
	for _, role := range config.RunnerRoles {
		if cfg.Runner.KindFor(role) == "claude" {
			roles = append(roles, role)
		}
	}
	if len(roles) == 0 && cfg.Runner.Kind != "claude" {
		return nil
	}
	who := strings.Join(roles, ", ")
	if who == "" {
		who = "no role"
	}

	bin := cfg.Runner.ClaudeBin
	if bin == "" {
		bin = "claude"
	}
	path, err := opts.LookPath(bin)
	if err != nil {
		return []Check{{Name: "claude", Status: Fail, Detail: fmt.Sprintf("runner.claude_bin %q not found (used by %s): install claude or set runner.claude_bin in .mill/config.toml", bin, who)}}
	}
	out, err := opts.Output(bin, "--version")
	if err != nil {
		return []Check{{Name: "claude", Status: Fail, Detail: fmt.Sprintf("`%s --version` failed (used by %s): %v; install claude or fix runner.claude_bin in .mill/config.toml", bin, who, err)}}
	}
	return []Check{{Name: "claude", Status: OK, Detail: fmt.Sprintf("claude %s at %s for %s (login not checked: that would spend tokens)", firstLine(out), path, who)}}
}
