package doctor

import (
	"encoding/json"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
)

// opencodeVersionRe matches what `opencode --version` prints for a 2.4.x release.
var opencodeVersionRe = regexp.MustCompile(`^(opencode )?v?2\.4\.\d+$`)

// checkOpencode checks the opencode install when some role runs on it, and returns no
// checks otherwise. It runs no model: only --version, `auth list` and `models`.
func checkOpencode(opts Options, cfg config.Config) []Check {
	var roles []string
	for _, role := range config.RunnerRoles {
		if cfg.Runner.KindFor(role) == "opencode" {
			roles = append(roles, role)
		}
	}
	if len(roles) == 0 {
		return nil
	}

	bin := cfg.Runner.Opencode.Bin
	var checks []Check
	add := func(name string, st Status, format string, a ...any) {
		checks = append(checks, Check{Name: name, Status: st, Detail: fmt.Sprintf(format, a...)})
	}
	skipRest := func() []Check {
		add("opencode_auth", Skip, "needs a working opencode")
		add("opencode_models", Skip, "needs a working opencode")
		return checks
	}

	if _, err := opts.LookPath(bin); err != nil {
		add("opencode", Fail, "opencode binary %q not found: install opencode or set runner.opencode.bin in .mill/config.toml", bin)
		return skipRest()
	}
	out, err := opts.Output(bin, "--version")
	if err != nil {
		add("opencode", Fail, "`%s --version` failed: %v; install opencode or set runner.opencode.bin in .mill/config.toml", bin, err)
		return skipRest()
	}
	if version := strings.TrimSpace(out); opencodeVersionRe.MatchString(version) {
		add("opencode", OK, "%s", version)
	} else {
		add("opencode", Warn, "`%s --version` printed %q: the runner was built for opencode 2.4's event format; install opencode 2.4.x", bin, version)
	}

	// JSON, because the text form says "No authenticated integrations" rather than
	// printing nothing, and its wording may change.
	var integrations []struct {
		Name        string            `json:"name"`
		Connections []json.RawMessage `json:"connections"`
	}
	if out, err := opts.Output(bin, "auth", "list", "--format", "json"); err != nil {
		add("opencode_auth", Fail, "`%s auth list` failed: %v; run it yourself to see why", bin, err)
	} else if err := json.Unmarshal([]byte(out), &integrations); err != nil {
		add("opencode_auth", Fail, "cannot read the output of `%s auth list --format json`: %v; install opencode 2.4.x", bin, err)
	} else {
		var names []string
		for _, in := range integrations {
			if len(in.Connections) > 0 {
				names = append(names, in.Name)
			}
		}
		if len(names) == 0 {
			add("opencode_auth", Fail, "opencode has no credential: run `opencode auth login`")
		} else {
			add("opencode_auth", OK, "credentials for %s", strings.Join(names, ", "))
		}
	}

	out, err = opts.Output(bin, "models")
	if err != nil {
		add("opencode_models", Fail, "`%s models` failed: %v; run it yourself to see why", bin, err)
		return checks
	}
	listed := strings.Fields(out)
	var missing int
	for _, role := range roles {
		if model := cfg.Runner.Opencode.Models[role]; !slices.Contains(listed, model) {
			missing++
			add("opencode_model_"+role, Fail, "%s model %q is not listed by `%s models`: set runner.opencode.models.%s to a listed model, or log in to its provider with `opencode auth login`", role, model, bin, role)
		}
	}
	if missing == 0 {
		add("opencode_models", OK, "every configured role model is listed")
	}
	return checks
}
