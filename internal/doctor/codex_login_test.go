package doctor

import (
	"path/filepath"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// codexLoginScript writes a fake codex whose `login status` runs loginBody.
func codexLoginScript(t *testing.T, loginBody string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"case \"$1 $2\" in\n" +
		"  \"--version \") echo 'codex-cli 1.2.3';;\n" +
		"  \"debug models\") echo '" + codexListed + "';;\n" +
		"  \"login status\") " + loginBody + ";;\n" +
		"esac\n"
	path := filepath.Join(t.TempDir(), "codex")
	testenv.WriteExecutable(t, path, []byte(script))
	return path
}

func codexLoginCheck(t *testing.T, bin string) []Check {
	t.Helper()
	cfg := codexCfg("gpt-6", "gpt-6")
	cfg.Runner.Codex.Bin = bin
	opts := Options{}
	opts.defaults()
	return checkCodex(opts, cfg)
}

func TestCodexLoginStatusOnStderrIsOK(t *testing.T) {
	t.Parallel()
	bin := codexLoginScript(t, "echo 'Logged in using ChatGPT' >&2; exit 0")
	codexWant(t, codexLoginCheck(t, bin), "codex_auth", OK, "Logged in using ChatGPT")
}

func TestCodexLoginStatusOnStdoutIsOK(t *testing.T) {
	t.Parallel()
	bin := codexLoginScript(t, "echo 'Logged in using ChatGPT'; exit 0")
	codexWant(t, codexLoginCheck(t, bin), "codex_auth", OK, "Logged in using ChatGPT")
}

func TestCodexLoginNonZeroExitFails(t *testing.T) {
	t.Parallel()
	bin := codexLoginScript(t, "echo 'Not logged in'; exit 1")
	codexWant(t, codexLoginCheck(t, bin), "codex_auth", Fail, "Not logged in", "run `codex login`")
}

func TestCodexLoginMissingBinarySkipsAuth(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "no-such-codex")
	got := codexLoginCheck(t, bin)
	codexWant(t, got, "codex", Fail, "not found")
	codexWant(t, got, "codex_auth", Skip)
}
