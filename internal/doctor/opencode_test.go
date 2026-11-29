//go:build unix

package doctor

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	opencodeAuthed = `[{"id":"anthropic","name":"Anthropic","connections":[{"type":"env","name":"ANTHROPIC_API_KEY"}]}]`
	opencodeListed = "opencode/glm-5.3\nopencode/kimi-k3.1-pro\n"
)

// opencodeConfig puts the implementer and the verifier on opencode, and leaves the other
// roles on claude.
func opencodeConfig(bin string) string {
	return "check_cmd = \"true\"\n" +
		"[runner]\nkind = \"claude\"\n" +
		"[runner.roles]\nimplementer = \"opencode\"\nverifier = \"opencode\"\n" +
		"[runner.opencode]\nbin = \"" + bin + "\"\n" +
		"[runner.opencode.models]\nimplementer = \"opencode/glm-5.3\"\nverifier = \"opencode/kimi-k3.1-pro\"\n"
}

// opencodeRun runs doctor against a fake opencode script printing the given outputs. The
// script rejects every other call, so a check that ran a model would fail. It returns the
// report and the arguments of each call the script received.
func opencodeRun(t *testing.T, version, auth, models string) (Report, []string) {
	t.Helper()
	tmp := t.TempDir()
	bin, log := filepath.Join(tmp, "opencode"), filepath.Join(tmp, "calls")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\n"+
		"echo \"$*\" >> '"+log+"'\n"+
		"case \"$*\" in\n"+
		"--version) printf '%s\\n' '"+version+"' ;;\n"+
		"'auth list --format json') printf '%s\\n' '"+auth+"' ;;\n"+
		"models) printf '%s' '"+models+"' ;;\n"+
		"*) echo \"unexpected opencode call: $*\" >&2; exit 2 ;;\n"+
		"esac\n"))
	r := opencodeDoctor(t, opencodeConfig(bin), bin)
	b, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	return r, strings.Split(strings.TrimSpace(string(b)), "\n")
}

// opencodeDoctor runs doctor in a new repository. bin is looked up and run for real; the
// other tools are simulated.
func opencodeDoctor(t *testing.T, cfgText, bin string) Report {
	t.Helper()
	dir := gitRepo(t)
	initRepo(t, dir, cfgText)
	opts := fakeEnv{tools: goodTools}.opts(dir)
	lookPath, output := opts.LookPath, opts.Output
	opts.LookPath = func(name string) (string, error) {
		if name != bin {
			return lookPath(name)
		}
		return exec.LookPath(name)
	}
	opts.Output = func(name string, args ...string) (string, error) {
		if name != bin {
			return output(name, args...)
		}
		out, err := exec.Command(name, args...).Output()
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
	r, calls := opencodeRun(t, "opencode v2.4.1", opencodeAuthed, opencodeListed)
	if !r.OK {
		t.Fatalf("report not OK: %+v", r.Checks)
	}
	wantCheck(t, r, "opencode", OK, "2.4.1")
	wantCheck(t, r, "opencode_auth", OK, "Anthropic")
	wantCheck(t, r, "opencode_models", OK)
	if got, want := strings.Join(calls, "; "), "--version; auth list --format json; models"; got != want {
		t.Errorf("opencode calls = %q, want %q", got, want)
	}
}

func TestOpencodeOtherVersionWarns(t *testing.T) {
	t.Parallel()
	for version, want := range map[string]Status{
		"opencode v2.4.0":  OK,
		"2.4.12":           OK,
		"opencode v2.5.0":  Warn,
		"opencode v1.4.1":  Warn,
		"opencode v12.4.1": Warn,
		"something else":   Warn,
	} {
		r, _ := opencodeRun(t, version, opencodeAuthed, opencodeListed)
		wantCheck(t, r, "opencode", want, version)
		if want == Warn {
			wantCheck(t, r, "opencode", Warn, "the runner was built for opencode 2.4's event format")
		}
		if !r.OK {
			t.Errorf("%s: report not OK: %+v", version, r.Checks)
		}
	}
}

func TestOpencodeWithoutCredentialsFails(t *testing.T) {
	t.Parallel()
	for _, auth := range []string{"[]", `[{"name":"Anthropic","connections":[]}]`} {
		r, _ := opencodeRun(t, "opencode v2.4.1", auth, opencodeListed)
		wantCheck(t, r, "opencode_auth", Fail, "run `opencode auth login`")
		if r.OK {
			t.Errorf("%s: report OK, want failed", auth)
		}
	}
}

func TestOpencodeUnreadableAuthListFails(t *testing.T) {
	t.Parallel()
	r, _ := opencodeRun(t, "opencode v2.4.1", "No authenticated integrations", opencodeListed)
	wantCheck(t, r, "opencode_auth", Fail, "cannot read")
}

func TestOpencodeMissingModelFailsNamingRoleAndModel(t *testing.T) {
	t.Parallel()
	// A longer id that starts with the configured one does not count as listing it.
	r, _ := opencodeRun(t, "opencode v2.4.1", opencodeAuthed, "opencode/glm-5.3\nopencode/kimi-k3.1-pro-free\n")
	wantCheck(t, r, "opencode_model_verifier", Fail, "verifier", "opencode/kimi-k3.1-pro")
	if c, ok := byName(r)["opencode_model_implementer"]; ok {
		t.Errorf("listed model reported: %+v", c)
	}
	if r.OK {
		t.Error("report OK, want failed")
	}
}

func TestOpencodeMissingBinaryFails(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "opencode")
	r := opencodeDoctor(t, opencodeConfig(bin), bin)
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
	r := opencodeDoctor(t, "check_cmd = \"true\"\n[runner.opencode.models]\nverifier = \"opencode/glm-5.3\"\n", "opencode")
	for _, c := range r.Checks {
		if strings.HasPrefix(c.Name, "opencode") {
			t.Errorf("unexpected check %+v", c)
		}
	}
	if !r.OK {
		t.Errorf("report not OK: %+v", r.Checks)
	}
}
