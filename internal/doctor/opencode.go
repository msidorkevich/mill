package doctor

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/runner"
)

// checkOpencode checks the opencode install when some role runs on it, and returns no
// checks otherwise. It runs no model: only --version, `auth list` and `models`, each with
// the environment of runner.opencode.data_dir.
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
	dataDir := cfg.Runner.Opencode.DataDir
	env, err := runner.OpencodeDataEnv(dataDir)
	if err != nil {
		add("opencode", Fail, "%v", err)
		return skipRest()
	}
	run := func(args ...string) (string, error) { return opts.OutputEnv(env, bin, args...) }

	out, err := run("--version")
	if err != nil {
		add("opencode", Fail, "`%s --version` failed: %v; install opencode 1.19.x or 2.4.x or set runner.opencode.bin", bin, err)
		return skipRest()
	}
	series, version, err := runner.ParseOpencodeVersion(out)
	if err != nil {
		add("opencode", Fail, "%v (%s); install opencode 1.19.x or 2.4.x or set runner.opencode.bin", err, bin)
		return skipRest()
	}
	add("opencode", OK, "opencode %s at %s", version, bin)

	if series == "2.4" {
		checks = append(checks, opencodeAuthJSON(run, bin))
	} else {
		checks = append(checks, opencodeAuthText(opts, run, bin, dataDir))
	}

	out, err = run("models")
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

// opencodeAuthJSON checks the credentials of opencode 2.4.x. JSON, because the text form
// says "No authenticated integrations" rather than printing nothing, and its wording may
// change.
func opencodeAuthJSON(run func(...string) (string, error), bin string) Check {
	c := Check{Name: "opencode_auth", Status: Fail}
	var integrations []struct {
		Name        string            `json:"name"`
		Connections []json.RawMessage `json:"connections"`
	}
	out, err := run("auth", "list", "--format", "json")
	if err != nil {
		c.Detail = fmt.Sprintf("`%s auth list` failed: %v; run it yourself to see why", bin, err)
		return c
	}
	if err := json.Unmarshal([]byte(out), &integrations); err != nil {
		c.Detail = fmt.Sprintf("cannot read the output of `%s auth list --format json`: %v; install opencode 2.4.x", bin, err)
		return c
	}
	var names []string
	for _, in := range integrations {
		if len(in.Connections) > 0 {
			names = append(names, in.Name)
		}
	}
	if len(names) == 0 {
		c.Detail = "opencode has no credential: run `opencode auth login`"
		return c
	}
	c.Status, c.Detail = OK, "credentials for "+strings.Join(names, ", ")
	return c
}

// credentialCountRe matches the summary line of `opencode auth list` in 1.19.x, such as
// "└  2 credentials" or "0 environment variables".
var credentialCountRe = regexp.MustCompile(`\b(\d+) (credentials?|environment variables?)\b`)

// opencodeAuthText checks the credentials of opencode 1.19.x, which has no JSON form of
// `auth list`. A credential is listed when a summary line counts more than zero, or when
// a line is a "●" entry. Otherwise a non-empty auth.json in opencode's data directory
// counts, as it is where 1.19.x keeps its logins.
func opencodeAuthText(opts Options, run func(...string) (string, error), bin, dataDir string) Check {
	c := Check{Name: "opencode_auth", Status: Fail}
	out, err := run("auth", "list")
	if err != nil {
		c.Detail = fmt.Sprintf("`%s auth list` failed: %v; run it yourself to see why", bin, err)
		return c
	}
	if n := listedCredentials(out); n > 0 {
		c.Status, c.Detail = OK, fmt.Sprintf("`%s auth list` lists %d credential(s)", bin, n)
		return c
	}
	if path := opencodeAuthFile(opts, dataDir); path != "" {
		info, err := os.Stat(path)
		switch {
		case err == nil && info.Mode().IsRegular() && info.Size() > 0:
			c.Status, c.Detail = OK, fmt.Sprintf("credentials in %s", path)
			return c
		case err != nil && !os.IsNotExist(err):
			c.Detail = fmt.Sprintf("`%s auth list` lists no credential and %s cannot be read: %v; fix its permissions or run `opencode auth login`", bin, path, err)
			return c
		}
	}
	c.Detail = "opencode has no credential: run `opencode auth login`"
	return c
}

// listedCredentials counts the credentials in the text output of `opencode auth list`.
func listedCredentials(out string) int {
	counted, entries := 0, 0
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "●") {
			entries++
		}
		for _, m := range credentialCountRe.FindAllStringSubmatch(line, -1) {
			n, err := strconv.Atoi(m[1])
			if err == nil {
				counted += n
			}
		}
	}
	return max(counted, entries)
}

// opencodeAuthFile is where opencode 1.19.x keeps its logins: under the data_dir's data
// directory when set, else $XDG_DATA_HOME, else $HOME/.local/share. It is "" when none of
// them is known.
func opencodeAuthFile(opts Options, dataDir string) string {
	base := ""
	switch {
	case dataDir != "":
		base = filepath.Join(dataDir, "data")
	case opts.Getenv("XDG_DATA_HOME") != "":
		base = opts.Getenv("XDG_DATA_HOME")
	case opts.Getenv("HOME") != "":
		base = filepath.Join(opts.Getenv("HOME"), ".local", "share")
	default:
		return ""
	}
	return filepath.Join(base, "opencode", "auth.json")
}
