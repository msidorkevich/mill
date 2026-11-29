package runner

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// ocvFake is a fake opencode that prints a fixed --version and records its calls.
type ocvFake struct {
	bin, argsFile, pwdFile, probes string
}

// ocvWriteFake writes a fake opencode whose --version prints version (and appends a line to the
// probes file); any other call records argv and working directory and replays the edit fixture.
func ocvWriteFake(t *testing.T, version string) ocvFake {
	t.Helper()
	dir := t.TempDir()
	f := ocvFake{
		bin:      filepath.Join(dir, "opencode"),
		argsFile: filepath.Join(dir, "args"),
		pwdFile:  filepath.Join(dir, "pwd"),
		probes:   filepath.Join(dir, "probes"),
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "opencode", "v2.4.1-edit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		`if [ "$1" = --version ]; then echo probe >> ` + testenv.Quote(f.probes) + "; echo " + testenv.Quote(version) + "; exit 0; fi\n" +
		`printf '%s\0' "$@" > ` + testenv.Quote(f.argsFile) + "\n" +
		"pwd -P > " + testenv.Quote(f.pwdFile) + "\n" +
		"cat " + testenv.Quote(fixture) + "\n"
	testenv.WriteExecutable(t, f.bin, []byte(script))
	return f
}

// ocvArgs returns the argv of the fake's run call without argv[0], or nil if it never ran.
func ocvArgs(t *testing.T, f ocvFake) []string {
	t.Helper()
	b, err := os.ReadFile(f.argsFile)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}

// ocvProbes counts the --version calls the fake received.
func ocvProbes(t *testing.T, f ocvFake) int {
	t.Helper()
	b, err := os.ReadFile(f.probes)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "probe\n")
}

func TestOpencode24RunsStandaloneArchived(t *testing.T) {
	t.Parallel()
	f := ocvWriteFake(t, "2.4.1")
	req := opencodeReq(t)
	res := runOpencode(t, newTestOpencode(f.bin), req)
	if res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	want := []string{"run", "--standalone", "--archived", "--format", "json", "--model", opencodeTestModel, "do the thing"}
	if got := ocvArgs(t, f); !slices.Equal(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
}

func TestOpencode119RunsWithoutStandaloneFlagsInTheWorktree(t *testing.T) {
	t.Parallel()
	f := ocvWriteFake(t, "opencode 1.19.5")
	req := opencodeReq(t)
	res := runOpencode(t, newTestOpencode(f.bin), req)
	if res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	want := []string{"run", "--format", "json", "--model", opencodeTestModel, "do the thing"}
	if got := ocvArgs(t, f); !slices.Equal(got, want) {
		t.Fatalf("argv = %q, want %q", got, want)
	}
	pwd, err := os.ReadFile(f.pwdFile)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := filepath.EvalSymlinks(req.Dir)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(string(pwd)); got != dir {
		t.Fatalf("working directory = %s, want the worktree %s", got, dir)
	}
}

func TestOpencodeUnsupportedVersionFailsWithoutRunning(t *testing.T) {
	t.Parallel()
	f := ocvWriteFake(t, "3.0.0")
	req := opencodeReq(t)
	res := runOpencode(t, newTestOpencode(f.bin), req)
	if res.Status != StatusError || res.Error != "opencode 3.0.0 is not supported: use 1.19.x or 2.4.x" {
		t.Fatalf("result = %+v, want an error naming the unsupported version", res)
	}
	if got := ocvArgs(t, f); got != nil {
		t.Fatalf("the fake received %q, want no run", got)
	}
}

func TestOpencodeVersionProbeRunsOncePerBin(t *testing.T) {
	t.Parallel()
	f := ocvWriteFake(t, "v2.4.1")
	for i := 0; i < 2; i++ {
		if res := runOpencode(t, newTestOpencode(f.bin), opencodeReq(t)); res.Status != StatusOK {
			t.Fatalf("run %d: result = %+v", i+1, res)
		}
	}
	if n := ocvProbes(t, f); n != 1 {
		t.Fatalf("--version ran %d times across two runs, want 1", n)
	}
}

func TestOpencodeVersionProbeFailureNamesTheCommand(t *testing.T) {
	t.Parallel()
	bin := filepath.Join(t.TempDir(), "opencode")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\nexit 3\n"))
	res := runOpencode(t, newTestOpencode(bin), opencodeReq(t))
	if res.Status != StatusError || !strings.Contains(res.Error, bin+" --version") ||
		!strings.Contains(res.Error, "install opencode 1.19.x or 2.4.x or set runner.opencode.bin") {
		t.Fatalf("result = %+v", res)
	}
}

func TestParseOpencodeVersion(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		out, series, version, err string
	}{
		{out: "1.19.5\n", series: "1.19", version: "1.19.5"},
		{out: "v2.4.1", series: "2.4", version: "2.4.1"},
		{out: "  opencode 2.4.0  \n", series: "2.4", version: "2.4.0"},
		{out: "opencode v1.19.0", series: "1.19", version: "1.19.0"},
		{out: "3.0.0", err: "opencode 3.0.0 is not supported: use 1.19.x or 2.4.x"},
		{out: "1.18.9", err: "opencode 1.18.9 is not supported: use 1.19.x or 2.4.x"},
		{out: "2.40.1", err: "opencode 2.40.1 is not supported: use 1.19.x or 2.4.x"},
		{out: "command not found\n", err: "opencode command not found is not supported: use 1.19.x or 2.4.x"},
		{out: "", err: "opencode  is not supported: use 1.19.x or 2.4.x"},
	} {
		series, version, err := ParseOpencodeVersion(tc.out)
		if tc.err != "" {
			if err == nil || err.Error() != tc.err {
				t.Errorf("ParseOpencodeVersion(%q) error = %v, want %q", tc.out, err, tc.err)
			}
			continue
		}
		if err != nil || series != tc.series || version != tc.version {
			t.Errorf("ParseOpencodeVersion(%q) = %q, %q, %v; want %q, %q", tc.out, series, version, err, tc.series, tc.version)
		}
	}
}
