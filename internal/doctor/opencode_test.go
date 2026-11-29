//go:build unix

package doctor

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	ocdocAuthedJSON = `[{"id":"anthropic","name":"Anthropic","connections":[{"type":"env","name":"ANTHROPIC_API_KEY"}]}]`
	ocdocAuthedText = "┌  Credentials ~/.local/share/opencode/auth.json\n│\n●  Anthropic api\n│\n└  1 credentials\n"
	ocdocNoAuthText = "┌  Credentials ~/.local/share/opencode/auth.json\n│\n└  0 credentials\n"
	ocdocListed     = "opencode/glm-5.3\nopencode/kimi-k3.1-pro\n"
)

// ocdocFake describes what a fake opencode binary prints.
type ocdocFake struct {
	version  string // `--version`
	authJSON string // `auth list --format json` (2.4.x)
	authText string // `auth list` (1.19.x)
	models   string // `models`
}

// ocdocGood19 and ocdocGood24 are fakes with credentials and every configured model.
func ocdocGood19() ocdocFake {
	return ocdocFake{version: "1.19.5", authText: ocdocAuthedText, models: ocdocListed}
}

func ocdocGood24() ocdocFake {
	return ocdocFake{version: "opencode v2.4.1", authJSON: ocdocAuthedJSON, models: ocdocListed}
}

// ocdocConfig puts the implementer and the verifier on opencode, and leaves the other
// roles on claude. extra is appended to the [runner.opencode] table.
func ocdocConfig(bin, extra string) string {
	return "check_cmd = \"true\"\n" +
		"[runner]\nkind = \"claude\"\n" +
		"[runner.roles]\nimplementer = \"opencode\"\nverifier = \"opencode\"\n" +
		"[runner.opencode]\nbin = \"" + bin + "\"\n" + extra +
		"[runner.opencode.models]\nimplementer = \"opencode/glm-5.3\"\nverifier = \"opencode/kimi-k3.1-pro\"\n"
}

// ocdocResult is what a doctor run against a fake opencode left behind.
type ocdocResult struct {
	r     Report
	calls []string // arguments of each call the fake received
	env   []string // the XDG variables the fake saw, one "call: K=V ..." line per call
}

// ocdocRun runs doctor against a fake opencode script. The script rejects every call it
// does not know, so a check that ran a model would fail. extra is added to the
// [runner.opencode] table; getenv is what doctor's Getenv returns.
func ocdocRun(t *testing.T, fake ocdocFake, extra string, getenv map[string]string) ocdocResult {
	t.Helper()
	tmp := t.TempDir()
	bin, log, envLog := filepath.Join(tmp, "opencode"), filepath.Join(tmp, "calls"), filepath.Join(tmp, "env")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\n"+
		"echo \"$*\" >> '"+log+"'\n"+
		"echo \"$*: XDG_DATA_HOME=$XDG_DATA_HOME XDG_CONFIG_HOME=$XDG_CONFIG_HOME XDG_STATE_HOME=$XDG_STATE_HOME XDG_CACHE_HOME=$XDG_CACHE_HOME\" >> '"+envLog+"'\n"+
		"case \"$*\" in\n"+
		"--version) printf '%s\\n' '"+fake.version+"' ;;\n"+
		"'auth list --format json') printf '%s\\n' '"+fake.authJSON+"' ;;\n"+
		"'auth list') printf '%s' '"+fake.authText+"' ;;\n"+
		"models) printf '%s' '"+fake.models+"' ;;\n"+
		"*) echo \"unexpected opencode call: $*\" >&2; exit 2 ;;\n"+
		"esac\n"))
	r := ocdocDoctor(t, ocdocConfig(bin, extra), bin, getenv)
	return ocdocResult{r: r, calls: ocdocLines(t, log), env: ocdocLines(t, envLog)}
}

func ocdocLines(t *testing.T, path string) []string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(b)), "\n")
}

// ocdocDoctor runs doctor in a new repository. bin is looked up and run for real, with
// the environment doctor passes; the other tools are simulated.
func ocdocDoctor(t *testing.T, cfgText, bin string, getenv map[string]string) Report {
	t.Helper()
	dir := gitRepo(t)
	initRepo(t, dir, cfgText)
	opts := fakeEnv{tools: goodTools, getenv: getenv}.opts(dir)
	lookPath := opts.LookPath
	opts.LookPath = func(name string) (string, error) {
		if name != bin {
			return lookPath(name)
		}
		return exec.LookPath(name)
	}
	opts.OutputEnv = func(env []string, name string, args ...string) (string, error) {
		if name != bin {
			return "", fmt.Errorf("unexpected command %s", name)
		}
		cmd := exec.Command(name, args...)
		cmd.Env = append(os.Environ(), env...)
		out, err := cmd.Output()
		return string(out), err
	}
	return Run(context.Background(), opts)
}

func wantCheck(t *testing.T, r Report, name string, st Status, detail ...string) {
	t.Helper()
	got, ok := byName(r)[name]
	if !ok || got.Status != st {
		t.Errorf("%s = %+v (present %v), want %s", name, got, ok, st)
		return
	}
	for _, d := range detail {
		if !strings.Contains(got.Detail, d) {
			t.Errorf("%s detail %q lacks %q", name, got.Detail, d)
		}
	}
}

func TestOpencodeAllGoodRunsNoModel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		fake      ocdocFake
		version   string
		authCheck string
		calls     string
	}{
		{ocdocGood19(), "1.19.5", "1 credential", "--version; auth list; models"},
		{ocdocGood24(), "2.4.1", "Anthropic", "--version; auth list --format json; models"},
	} {
		res := ocdocRun(t, tc.fake, "", nil)
		if !res.r.OK {
			t.Fatalf("%s: report not OK: %+v", tc.version, res.r.Checks)
		}
		wantCheck(t, res.r, "opencode", OK, tc.version)
		wantCheck(t, res.r, "opencode_auth", OK, tc.authCheck)
		wantCheck(t, res.r, "opencode_models", OK)
		if got := strings.Join(res.calls, "; "); got != tc.calls {
			t.Errorf("%s: opencode calls = %q, want %q", tc.version, got, tc.calls)
		}
	}
}

func TestOpencodeSupportedVersionsPass(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"opencode v2.4.0", "2.4.12", "v1.19.0", "opencode 1.19.5"} {
		fake := ocdocGood24()
		if strings.Contains(version, "1.19") {
			fake = ocdocGood19()
		}
		fake.version = version
		res := ocdocRun(t, fake, "", nil)
		wantCheck(t, res.r, "opencode", OK, strings.TrimPrefix(strings.TrimPrefix(version, "opencode "), "v"))
		if !res.r.OK {
			t.Errorf("%s: report not OK: %+v", version, res.r.Checks)
		}
	}
}

func TestOpencodeUnsupportedVersionFailsAndSkipsTheRest(t *testing.T) {
	t.Parallel()
	for _, version := range []string{"3.0.0", "opencode v2.5.0", "1.4.1", "something else"} {
		fake := ocdocGood24()
		fake.version = version
		res := ocdocRun(t, fake, "", nil)
		wantCheck(t, res.r, "opencode", Fail, "not supported", "install opencode 1.19.x or 2.4.x or set runner.opencode.bin")
		wantCheck(t, res.r, "opencode_auth", Skip)
		wantCheck(t, res.r, "opencode_models", Skip)
		if got := strings.Join(res.calls, "; "); got != "--version" {
			t.Errorf("%s: opencode calls = %q, want only --version", version, got)
		}
		if res.r.OK {
			t.Errorf("%s: report OK, want failed", version)
		}
	}
}

func TestOpencode24WithoutCredentialsFails(t *testing.T) {
	t.Parallel()
	for _, auth := range []string{"[]", `[{"name":"Anthropic","connections":[]}]`} {
		fake := ocdocGood24()
		fake.authJSON = auth
		res := ocdocRun(t, fake, "", nil)
		wantCheck(t, res.r, "opencode_auth", Fail, "run `opencode auth login`")
		if res.r.OK {
			t.Errorf("%s: report OK, want failed", auth)
		}
	}
}

func TestOpencode24UnreadableAuthListFails(t *testing.T) {
	t.Parallel()
	fake := ocdocGood24()
	fake.authJSON = "No authenticated integrations"
	res := ocdocRun(t, fake, "", nil)
	wantCheck(t, res.r, "opencode_auth", Fail, "cannot read", "auth list --format json")
}

func TestOpencode19WithoutCredentialsFails(t *testing.T) {
	t.Parallel()
	for name, getenv := range map[string]map[string]string{
		"no home":      nil,
		"empty home":   {"HOME": t.TempDir()},
		"empty xdg":    {"XDG_DATA_HOME": t.TempDir()},
		"empty auth":   {"XDG_DATA_HOME": ocdocAuthFile(t, t.TempDir(), "")},
		"text nothing": {"HOME": t.TempDir()},
	} {
		fake := ocdocGood19()
		fake.authText = ocdocNoAuthText
		if name == "text nothing" {
			fake.authText = ""
		}
		res := ocdocRun(t, fake, "", getenv)
		wantCheck(t, res.r, "opencode_auth", Fail, "run `opencode auth login`")
		if res.r.OK {
			t.Errorf("%s: report OK, want failed", name)
		}
	}
}

// ocdocAuthFile writes content to <base>/opencode/auth.json and returns base.
func ocdocAuthFile(t *testing.T, base, content string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(base, "opencode"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, "opencode", "auth.json"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return base
}

func TestOpencode19AuthFileFallbackPasses(t *testing.T) {
	t.Parallel()
	const auth = `{"anthropic":{"type":"api","key":"x"}}`
	home := t.TempDir()
	share := ocdocAuthFile(t, filepath.Join(home, ".local", "share"), auth)
	xdg := ocdocAuthFile(t, t.TempDir(), auth)
	dataDir := t.TempDir()
	ocdocAuthFile(t, filepath.Join(dataDir, "data"), auth)
	for _, tc := range []struct {
		name, extra string
		getenv      map[string]string
		path        string
	}{
		{"home", "", map[string]string{"HOME": home}, filepath.Join(share, "opencode", "auth.json")},
		{"xdg", "", map[string]string{"XDG_DATA_HOME": xdg, "HOME": t.TempDir()}, filepath.Join(xdg, "opencode", "auth.json")},
		// data_dir wins over the environment, which here has no auth.json.
		{"data_dir", "data_dir = \"" + dataDir + "\"\n", map[string]string{"XDG_DATA_HOME": t.TempDir()}, filepath.Join(dataDir, "data", "opencode", "auth.json")},
	} {
		fake := ocdocGood19()
		fake.authText = ocdocNoAuthText
		res := ocdocRun(t, fake, tc.extra, tc.getenv)
		wantCheck(t, res.r, "opencode_auth", OK, tc.path)
		if !res.r.OK {
			t.Errorf("%s: report not OK: %+v", tc.name, res.r.Checks)
		}
	}
}

func TestOpencodeMissingModelFailsNamingRoleAndModel(t *testing.T) {
	t.Parallel()
	for _, fake := range []ocdocFake{ocdocGood19(), ocdocGood24()} {
		// A longer id that starts with the configured one does not count as listing it.
		fake.models = "opencode/glm-5.3\nopencode/kimi-k3.1-pro-free\n"
		res := ocdocRun(t, fake, "", nil)
		wantCheck(t, res.r, "opencode_model_verifier", Fail, "verifier", "opencode/kimi-k3.1-pro")
		if c, ok := byName(res.r)["opencode_model_implementer"]; ok {
			t.Errorf("%s: listed model reported: %+v", fake.version, c)
		}
		if _, ok := byName(res.r)["opencode_models"]; ok {
			t.Errorf("%s: opencode_models reported OK despite a missing model", fake.version)
		}
		if res.r.OK {
			t.Errorf("%s: report OK, want failed", fake.version)
		}
	}
}

func TestOpencodeDataDirReachesEveryCall(t *testing.T) {
	t.Parallel()
	for _, fake := range []ocdocFake{ocdocGood19(), ocdocGood24()} {
		dataDir := filepath.Join(t.TempDir(), "oc")
		res := ocdocRun(t, fake, "data_dir = \""+dataDir+"\"\n", nil)
		if !res.r.OK {
			t.Fatalf("%s: report not OK: %+v", fake.version, res.r.Checks)
		}
		want := fmt.Sprintf("XDG_DATA_HOME=%[1]s/data XDG_CONFIG_HOME=%[1]s/config XDG_STATE_HOME=%[1]s/state XDG_CACHE_HOME=%[1]s/cache", dataDir)
		if len(res.env) != 3 {
			t.Errorf("%s: env lines = %q, want one per call", fake.version, res.env)
		}
		for _, line := range res.env {
			if !strings.HasSuffix(line, ": "+want) {
				t.Errorf("%s: fake saw %q, want %q", fake.version, line, want)
			}
		}
	}
}

func TestOpencodeUnusableDataDirFails(t *testing.T) {
	t.Parallel()
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "opencode")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\nexit 2\n"))
	r := ocdocDoctor(t, ocdocConfig(bin, "data_dir = \""+file+"\"\n"), bin, nil)
	wantCheck(t, r, "opencode", Fail, "runner.opencode.data_dir")
	wantCheck(t, r, "opencode_auth", Skip)
	wantCheck(t, r, "opencode_models", Skip)
}

func TestOpencodeMissingBinaryFails(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "opencode")
	r := ocdocDoctor(t, ocdocConfig(bin, ""), bin, nil)
	wantCheck(t, r, "opencode", Fail, "install opencode or set runner.opencode.bin")
	wantCheck(t, r, "opencode_auth", Skip)
	wantCheck(t, r, "opencode_models", Skip)
	if r.OK {
		t.Error("report OK, want failed")
	}
}

func TestOpencodeUnusedAddsNoCheck(t *testing.T) {
	t.Parallel()
	// An [runner.opencode] table alone does not put any role on opencode.
	r := ocdocDoctor(t, "check_cmd = \"true\"\n[runner.opencode.models]\nverifier = \"opencode/glm-5.3\"\n", "opencode", nil)
	for _, c := range r.Checks {
		if strings.HasPrefix(c.Name, "opencode") {
			t.Errorf("unexpected check %+v", c)
		}
	}
	if !r.OK {
		t.Errorf("report not OK: %+v", r.Checks)
	}
}
