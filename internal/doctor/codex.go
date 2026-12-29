package doctor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
)

// checkCodex checks the codex install when some role runs on it, and returns no checks
// otherwise. It runs no model: only --version, `login status` and `debug models`.
func checkCodex(opts Options, cfg config.Config) []Check {
	var roles []string
	for _, role := range config.RunnerRoles {
		if cfg.Runner.KindFor(role) == "codex" {
			roles = append(roles, role)
		}
	}
	if len(roles) == 0 {
		return nil
	}

	bin := cfg.Runner.Codex.Bin
	var checks []Check
	add := func(name string, st Status, format string, a ...any) {
		checks = append(checks, Check{Name: name, Status: st, Detail: fmt.Sprintf(format, a...)})
	}

	path, err := opts.LookPath(bin)
	if err != nil {
		add("codex", Fail, "codex binary %q not found: install codex or set runner.codex.codex_bin in .mill/config.toml", bin)
		add("codex_auth", Skip, "needs a working codex")
		add("codex_models", Skip, "needs a working codex")
		return checks
	}
	out, err := opts.Output(bin, "--version")
	if err != nil {
		add("codex", Fail, "`%s --version` failed: %v; install codex or set runner.codex.codex_bin", bin, err)
		add("codex_auth", Skip, "needs a working codex")
		add("codex_models", Skip, "needs a working codex")
		return checks
	}
	add("codex", OK, "%s at %s", firstLine(out), path)

	out, err = opts.CombinedOutput(bin, "login", "status")
	var exitErr *exec.ExitError
	var probeExit *ptimeExitError
	switch {
	case err != nil && !errors.As(err, &exitErr) && !errors.As(err, &probeExit):
		add("codex_auth", Fail, "`%s login status` failed: %v; run `codex login`", bin, err)
	case err != nil:
		detail := firstLine(out)
		if detail == "" {
			detail = err.Error()
		}
		add("codex_auth", Fail, "codex is not logged in (%s); run `codex login`", detail)
	default:
		add("codex_auth", OK, "%s", firstLine(out))
	}

	out, err = opts.Output(bin, "debug", "models")
	if err != nil {
		add("codex_models", Fail, "`%s debug models` failed: %v; run it yourself to see why", bin, err)
		return checks
	}
	listed, err := parseCodexModels(out)
	if err != nil {
		add("codex_models", Fail, "cannot read the output of `%s debug models`: %v; update codex", bin, err)
		return checks
	}
	var bad []string
	for _, role := range roles {
		slug := cfg.Runner.Codex.Models[role]
		if !listed[slug] {
			bad = append(bad, fmt.Sprintf("%s model %q", role, slug))
		}
	}
	if len(bad) > 0 {
		add("codex_models", Fail, "not listed by `%s debug models` (visibility \"list\"): %s; pick a slug from `codex debug models` and set runner.codex.models.<role>", bin, strings.Join(bad, ", "))
		return checks
	}
	add("codex_models", OK, "models listed for %s", strings.Join(roles, ", "))
	return checks
}

// parseCodexModels returns the slugs with visibility "list" from the output of
// `codex debug models`: a top-level array, or an object with a "models" array.
func parseCodexModels(out string) (map[string]bool, error) {
	type entry struct {
		Slug       string `json:"slug"`
		Visibility string `json:"visibility"`
	}
	var entries []entry
	if err := json.Unmarshal([]byte(out), &entries); err != nil {
		var obj struct {
			Models *[]entry `json:"models"`
		}
		if err2 := json.Unmarshal([]byte(out), &obj); err2 != nil || obj.Models == nil {
			return nil, fmt.Errorf("not a JSON array of models or an object with a models array")
		}
		entries = *obj.Models
	}
	listed := map[string]bool{}
	for _, e := range entries {
		if e.Visibility == "list" {
			listed[e.Slug] = true
		}
	}
	return listed, nil
}

// firstLine returns the first non-empty line of s, trimmed.
func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			return line
		}
	}
	return ""
}
