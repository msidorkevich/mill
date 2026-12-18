package doctor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// toolchainRepo is an initialized repository with config text cfgText, a .gitignore of
// gitignore ("" writes none) and a fake tool script at the root named tool running script.
func toolchainRepo(t *testing.T, cfgText, gitignore, script string) string {
	t.Helper()
	dir := gitRepo(t)
	p := initRepo(t, dir, cfgText)
	if gitignore != "" {
		if err := os.WriteFile(filepath.Join(p.Root, ".gitignore"), []byte(gitignore), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if script != "" {
		testenv.WriteExecutable(t, filepath.Join(p.Root, "tool"), []byte("#!/bin/sh\n"+script+"\n"))
	}
	return dir
}

func runToolchainDoctor(dir string, timeout time.Duration) Report {
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.CmdTimeout = timeout
	return Run(context.Background(), o)
}

// checksNamed returns the checks of r named name, in order.
func checksNamed(r Report, name string) []Check {
	var out []Check
	for _, c := range r.Checks {
		if c.Name == name {
			out = append(out, c)
		}
	}
	return out
}

const toolVersionScript = `[ "$1" = --version ] || exit 3
echo
echo "----------"
echo "Tool 1.2.3"
echo "Runtime: 7"`

func TestDoctorRunsDoctorCmds(t *testing.T) {
	t.Parallel()
	cfg := "check_cmd = \"make check\"\ndoctor_cmds = [\"./tool --version\", \"echo second\"]\n"
	r := runToolchainDoctor(toolchainRepo(t, cfg, "", toolVersionScript), testenv.HangLimit(t))
	cs := checksNamed(r, "toolchain")
	if len(cs) != 2 {
		t.Fatalf("toolchain checks = %+v, want 2", cs)
	}
	if cs[0].Status != OK || !strings.Contains(cs[0].Detail, "Tool 1.2.3") || strings.Contains(cs[0].Detail, "----") {
		t.Errorf("first toolchain = %s (%s), want ok with Tool 1.2.3", cs[0].Status, cs[0].Detail)
	}
	if cs[1].Status != OK || !strings.Contains(cs[1].Detail, "second") {
		t.Errorf("second toolchain = %s (%s), want ok with second", cs[1].Status, cs[1].Detail)
	}
	if !r.OK {
		t.Fatalf("report not OK: %+v", r.Checks)
	}
}

func TestDoctorFailsWhenDoctorCmdFails(t *testing.T) {
	t.Parallel()
	tests := []struct{ name, script, want string }{
		{"exits non-zero", "echo 'ERROR: TOOL_HOME is set to an invalid directory' >&2; exit 1", "TOOL_HOME is set to an invalid directory"},
		{"prints nothing", "echo '---'", "printed nothing"},
	}
	for _, tt := range tests {
		cfg := "check_cmd = \"make check\"\ndoctor_cmds = [\"./tool --version\"]\n"
		dir := toolchainRepo(t, cfg, "", tt.script)
		r := runToolchainDoctor(dir, testenv.HangLimit(t))
		c := byName(r)["toolchain"]
		if c.Status != Fail {
			t.Errorf("%s: toolchain = %s (%s), want fail", tt.name, c.Status, c.Detail)
			continue
		}
		for _, want := range []string{"./tool --version in ", " failed: ", tt.want, "check that the command runs (and any tool environment such as env_allow variables)"} {
			if !strings.Contains(c.Detail, want) {
				t.Errorf("%s: detail %q lacks %q", tt.name, c.Detail, want)
			}
		}
		if r.OK {
			t.Errorf("%s: report OK with a failing doctor command", tt.name)
		}
	}
}

func TestDoctorCmdTimesOut(t *testing.T) {
	t.Parallel()
	script, running := hangingScript(t)
	// One process from start to end: doctor kills the shell it starts, not that shell's children.
	cfg := "check_cmd = \"make check\"\ndoctor_cmds = [\"exec sh ./tool\"]\n"
	r := runToolchainDoctor(toolchainRepo(t, cfg, "", script), 200*time.Millisecond)
	testenv.Eventually(t, "every process of the timed-out command to be gone", func() bool { return !running() })
	c := byName(r)["toolchain"]
	if c.Status != Fail || !strings.Contains(c.Detail, "timed out after 200ms") {
		t.Fatalf("toolchain = %s (%s), want fail naming the timeout", c.Status, c.Detail)
	}
	if r.OK {
		t.Fatal("report OK with a timed-out doctor command")
	}
}

func TestDoctorWarnsAboutUnignoredPaths(t *testing.T) {
	t.Parallel()
	tests := []struct {
		gitignore string
		status    Status
		missing   string
	}{
		{"", Warn, "out/, .cache/, app.log"},
		{"out/\n*.log\n", Warn, ".cache/"},
		{"/out\n.cache\napp.log\n", OK, ""},
	}
	for _, tt := range tests {
		cfg := "check_cmd = \"make check\"\nignored_paths = [\"out/\", \".cache/\", \"app.log\"]\n"
		r := runToolchainDoctor(toolchainRepo(t, cfg, tt.gitignore, ""), testenv.HangLimit(t))
		cs := checksNamed(r, "ignored_paths")
		if len(cs) != 1 {
			t.Errorf(".gitignore %q: ignored_paths checks = %+v, want 1", tt.gitignore, cs)
			continue
		}
		c := cs[0]
		if c.Status != tt.status {
			t.Errorf(".gitignore %q: ignored_paths = %s (%s), want %s", tt.gitignore, c.Status, c.Detail, tt.status)
		}
		if tt.missing != "" {
			want := "git does not ignore " + tt.missing + ": add them to .gitignore"
			if !strings.Contains(c.Detail, want) {
				t.Errorf(".gitignore %q: detail %q lacks %q", tt.gitignore, c.Detail, want)
			}
		}
		if !r.OK {
			t.Errorf(".gitignore %q: report not OK: %+v", tt.gitignore, r.Checks)
		}
	}
}

func TestDoctorSkipsToolchainChecksWithoutKeys(t *testing.T) {
	t.Parallel()
	// Build files of a known tool do not make doctor run or check anything.
	dir := toolchainRepo(t, `check_cmd = "make check"`, "", "exit 1")
	for _, name := range []string{"gradlew", "settings.gradle.kts", "go.mod"} {
		testenv.WriteExecutable(t, filepath.Join(dir, name), []byte("#!/bin/sh\nexit 1\n"))
	}
	r := runToolchainDoctor(dir, testenv.HangLimit(t))
	for _, name := range []string{"toolchain", "ignored_paths", "gradle"} {
		if cs := checksNamed(r, name); len(cs) != 0 {
			t.Errorf("%s checks without doctor_cmds or ignored_paths: %+v", name, cs)
		}
	}
	if !r.OK {
		t.Fatalf("report not OK: %+v", r.Checks)
	}
}
