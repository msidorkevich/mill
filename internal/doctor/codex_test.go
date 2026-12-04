package doctor

import (
	"errors"
	"os/exec"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
)

const codexListed = `[{"slug":"gpt-6","visibility":"list"},{"slug":"gpt-6-mini","visibility":"list"},{"slug":"secret","visibility":"hide"}]`

// codexCfg puts the implementer and verifier on codex with the given models.
func codexCfg(impl, ver string) config.Config {
	var cfg config.Config
	cfg.Runner.Kind = "claude"
	cfg.Runner.Roles = map[string]string{"implementer": "codex", "verifier": "codex"}
	cfg.Runner.Codex.Bin = "codex"
	cfg.Runner.Codex.Models = map[string]string{"implementer": impl, "verifier": ver}
	return cfg
}

// codexOpts fakes codex: outputs maps the arguments to stdout, errs to a failure.
func codexOpts(missing bool, outputs map[string]string, errs map[string]error) Options {
	return Options{
		CombinedOutput: func(name string, args ...string) (string, error) {
			key := strings.Join(args, " ")
			return outputs[key], errs[key]
		},
		LookPath: func(name string) (string, error) {
			if missing {
				return "", errors.New("not found")
			}
			return "/fake/bin/" + name, nil
		},
		Output: func(name string, args ...string) (string, error) {
			key := strings.Join(args, " ")
			if err := errs[key]; err != nil {
				return "", err
			}
			return outputs[key], nil
		},
	}
}

func codexGood() map[string]string {
	return map[string]string{
		"--version":    "codex-cli 1.2.3\n",
		"login status": "Logged in using ChatGPT\n",
		"debug models": codexListed,
	}
}

func codexByName(checks []Check) map[string]Check {
	m := map[string]Check{}
	for _, c := range checks {
		m[c.Name] = c
	}
	return m
}

func codexWant(t *testing.T, checks []Check, name string, st Status, detail ...string) {
	t.Helper()
	got, ok := codexByName(checks)[name]
	if !ok || got.Status != st {
		t.Fatalf("%s = %+v (present %v), want %s", name, got, ok, st)
	}
	for _, d := range detail {
		if !strings.Contains(got.Detail, d) {
			t.Errorf("%s detail %q lacks %q", name, got.Detail, d)
		}
	}
}

func TestCodexNoCodexRoleReportsNoChecks(t *testing.T) {
	t.Parallel()
	cfg := codexCfg("gpt-6", "gpt-6")
	cfg.Runner.Roles = nil
	if got := checkCodex(codexOpts(false, codexGood(), nil), cfg); len(got) != 0 {
		t.Errorf("checks = %+v, want none", got)
	}
}

func TestCodexAllGood(t *testing.T) {
	t.Parallel()
	got := checkCodex(codexOpts(false, codexGood(), nil), codexCfg("gpt-6", "gpt-6-mini"))
	codexWant(t, got, "codex", OK, "codex-cli 1.2.3", "/fake/bin/codex")
	codexWant(t, got, "codex_auth", OK, "Logged in")
	codexWant(t, got, "codex_models", OK, "implementer", "verifier")
}

func TestCodexMissingBinarySkipsRest(t *testing.T) {
	t.Parallel()
	got := checkCodex(codexOpts(true, codexGood(), nil), codexCfg("gpt-6", "gpt-6"))
	codexWant(t, got, "codex", Fail, "install codex or set runner.codex.codex_bin")
	codexWant(t, got, "codex_auth", Skip, "needs a working codex")
	codexWant(t, got, "codex_models", Skip, "needs a working codex")
}

func TestCodexVersionFailure(t *testing.T) {
	t.Parallel()
	errs := map[string]error{"--version": errors.New("boom")}
	got := checkCodex(codexOpts(false, codexGood(), errs), codexCfg("gpt-6", "gpt-6"))
	codexWant(t, got, "codex", Fail)
	codexWant(t, got, "codex_auth", Skip)
}

func TestCodexAuthNotLoggedIn(t *testing.T) {
	t.Parallel()
	out := codexGood()
	out["login status"] = "Not logged in\n"
	errs := map[string]error{"login status": &exec.ExitError{}}
	got := checkCodex(codexOpts(false, out, errs), codexCfg("gpt-6", "gpt-6"))
	codexWant(t, got, "codex_auth", Fail, "Not logged in", "codex login")

	errs = map[string]error{"login status": &exec.ExitError{}}
	got = checkCodex(codexOpts(false, codexGood(), errs), codexCfg("gpt-6", "gpt-6"))
	codexWant(t, got, "codex_auth", Fail, "codex login")
}

func TestCodexAuthCommandThatCannotStartFails(t *testing.T) {
	t.Parallel()
	errs := map[string]error{"login status": errors.New("fork/exec: permission denied")}
	got := checkCodex(codexOpts(false, codexGood(), errs), codexCfg("gpt-6", "gpt-6"))
	codexWant(t, got, "codex_auth", Fail, "`codex login status` failed", "permission denied", "run `codex login`")
}

func TestCodexModelNotListedOrHidden(t *testing.T) {
	t.Parallel()
	got := checkCodex(codexOpts(false, codexGood(), nil), codexCfg("gpt-6", "nope"))
	codexWant(t, got, "codex_models", Fail, "verifier", "nope", "codex debug models")
	if c := codexByName(got)["codex_models"]; strings.Contains(c.Detail, "implementer") {
		t.Errorf("detail %q names a listed role", c.Detail)
	}

	got = checkCodex(codexOpts(false, codexGood(), nil), codexCfg("secret", "gpt-6"))
	codexWant(t, got, "codex_models", Fail, "implementer", "secret")
}

func TestCodexModelsObjectForm(t *testing.T) {
	t.Parallel()
	out := codexGood()
	out["debug models"] = `{"models":[{"slug":"gpt-6","visibility":"list"}]}`
	got := checkCodex(codexOpts(false, out, nil), codexCfg("gpt-6", "gpt-6"))
	codexWant(t, got, "codex_models", OK)
}

func TestCodexModelsUnparsableFails(t *testing.T) {
	t.Parallel()
	for _, bad := range []string{"not json", `{"other":1}`, ""} {
		out := codexGood()
		out["debug models"] = bad
		got := checkCodex(codexOpts(false, out, nil), codexCfg("gpt-6", "gpt-6"))
		codexWant(t, got, "codex_models", Fail)
	}
	errs := map[string]error{"debug models": errors.New("boom")}
	got := checkCodex(codexOpts(false, codexGood(), errs), codexCfg("gpt-6", "gpt-6"))
	codexWant(t, got, "codex_models", Fail)
}
