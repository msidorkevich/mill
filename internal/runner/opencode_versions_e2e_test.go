package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

// ocveVersion is one supported opencode version and what its fixtures must produce.
type ocveVersion struct {
	version               string
	flags                 []string // argv between "run" and "--format"
	editUsage, denyUsage  budget.Usage
	editOutput, denyWarns string
}

var ocveVersions = []ocveVersion{
	{
		version: "1.19.5",
		editUsage: budget.Usage{InputTokens: 11028, OutputTokens: 331, CacheReadTokens: 21760,
			CostUSD: 0.00618296 + 0.001567728 + 0.001270592},
		denyUsage: budget.Usage{InputTokens: 329, OutputTokens: 208, CacheReadTokens: 21248,
			CostUSD: 0.00128992 + 0.001470192},
		editOutput: `{"summary":"Read a.txt and appended the line \"world\" after the existing \"hello\" line.","files_changed":["a.txt"]}`,
		denyWarns:  "denied: bash: rm a.txt",
	},
	{
		version: "2.4.1",
		flags:   []string{"--standalone", "--archived"},
		editUsage: budget.Usage{InputTokens: 6656, OutputTokens: 152, CacheReadTokens: 22136,
			CostUSD: 0.00108441 + 0.00033631 + 0.00031776},
		denyUsage: budget.Usage{InputTokens: 7331, OutputTokens: 329, CacheReadTokens: 11904,
			CostUSD: 0.00122556 + 0.00039571},
		editOutput: `{"summary":"Read a.txt (contained 'hello') and appended the line 'world' to it using the edit tool","files_changed":["a.txt"]}`,
		denyWarns:  "denied: shell: rm a.txt",
	},
}

// ocveFake is a fake opencode of one version and the files it records.
type ocveFake struct {
	bin, argsFile, runEnv, probeEnv, probes string
}

// ocveWriteFake writes a fake opencode that answers --version with v.version, records the
// argv and environment of its calls, and replays v's fixture of the given kind.
func ocveWriteFake(t *testing.T, v ocveVersion, kind string) ocveFake {
	t.Helper()
	dir := t.TempDir()
	f := ocveFake{
		bin:      filepath.Join(dir, "opencode"),
		argsFile: filepath.Join(dir, "args"),
		runEnv:   filepath.Join(dir, "run-env"),
		probeEnv: filepath.Join(dir, "probe-env"),
		probes:   filepath.Join(dir, "probes"),
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "opencode", "v"+v.version+"-"+kind+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		`if [ "$1" = --version ]; then echo probe >> ` + testenv.Quote(f.probes) +
		"; env > " + testenv.Quote(f.probeEnv) + "; echo " + v.version + "; exit 0; fi\n" +
		`printf '%s\0' "$@" > ` + testenv.Quote(f.argsFile) + "\n" +
		"env > " + testenv.Quote(f.runEnv) + "\n" +
		"cat " + testenv.Quote(fixture) + "\n"
	testenv.WriteExecutable(t, f.bin, []byte(script))
	return f
}

func ocveRunner(bin, dataDir string) *Opencode {
	o := NewOpencode(bin, host.NewExec())
	o.Poll = 2 * time.Millisecond
	o.DataDir = dataDir
	return o
}

// ocveRun runs o with the summary schema and requires StatusOK.
func ocveRun(t *testing.T, o *Opencode) Result {
	t.Helper()
	req := opencodeReq(t)
	req.Schema = json.RawMessage(summarySchema)
	res := runOpencode(t, o, req)
	if res.Status != StatusOK {
		t.Fatalf("result = %+v, want ok", res)
	}
	return res
}

// ocveCheckArgv checks that the fake's last run used the argv of version v.
func ocveCheckArgv(t *testing.T, v ocveVersion, f ocveFake) {
	t.Helper()
	b, err := os.ReadFile(f.argsFile)
	if err != nil {
		t.Fatalf("fake opencode %s was not run: %v", v.version, err)
	}
	args := strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
	want := append([]string{"run"}, v.flags...)
	want = append(want, "--format", "json", "--model", opencodeTestModel)
	// The last argument is the prompt.
	if len(args) != len(want)+1 || !slices.Equal(args[:len(want)], want) {
		t.Fatalf("%s: argv = %q, want %q plus the prompt", v.version, args, want)
	}
}

// ocveCheckJSON checks that got and want are the same JSON value.
func ocveCheckJSON(t *testing.T, got []byte, want string) {
	t.Helper()
	var g, w any
	if err := json.Unmarshal(got, &g); err != nil {
		t.Fatalf("output %q is not JSON: %v", got, err)
	}
	if err := json.Unmarshal([]byte(want), &w); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g, w) {
		t.Fatalf("output = %s, want %s", got, want)
	}
}

func TestOpencodeVersionsE2EEdit(t *testing.T) {
	t.Parallel()
	for _, v := range ocveVersions {
		t.Run(v.version, func(t *testing.T) {
			t.Parallel()
			f := ocveWriteFake(t, v, "edit")
			res := ocveRun(t, ocveRunner(f.bin, ""))
			ocveCheckArgv(t, v, f)
			if !sameUsage(res.Usage, v.editUsage) || res.CostEstimated {
				t.Errorf("usage = %+v (estimated %v), want %+v reported", res.Usage, res.CostEstimated, v.editUsage)
			}
			ocveCheckJSON(t, res.Output, v.editOutput)
			if len(res.Warnings) != 0 {
				t.Errorf("warnings = %q, want none", res.Warnings)
			}
		})
	}
}

func TestOpencodeVersionsE2EDenied(t *testing.T) {
	t.Parallel()
	for _, v := range ocveVersions {
		t.Run(v.version, func(t *testing.T) {
			t.Parallel()
			f := ocveWriteFake(t, v, "denied")
			res := ocveRun(t, ocveRunner(f.bin, ""))
			ocveCheckArgv(t, v, f)
			if !slices.Equal(res.Warnings, []string{v.denyWarns}) {
				t.Errorf("warnings = %q, want %q", res.Warnings, v.denyWarns)
			}
			if !sameUsage(res.Usage, v.denyUsage) {
				t.Errorf("usage = %+v, want %+v", res.Usage, v.denyUsage)
			}
		})
	}
}

func TestOpencodeVersionsE2ETwoBinsKeepSeparateVersionsAndDataDirs(t *testing.T) {
	t.Parallel()
	fakes := make([]ocveFake, len(ocveVersions))
	runners := make([]*Opencode, len(ocveVersions))
	for i, v := range ocveVersions {
		fakes[i] = ocveWriteFake(t, v, "edit")
		runners[i] = ocveRunner(fakes[i].bin, filepath.Join(t.TempDir(), "oc"))
	}
	// Alternate between the runners so the second round uses the cached versions after the
	// other version has been probed.
	for round := range 2 {
		for i, v := range ocveVersions {
			f, o := fakes[i], runners[i]
			for _, p := range []string{f.argsFile, f.runEnv} {
				if err := os.Remove(p); err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
			}
			res := ocveRun(t, o)
			ocveCheckArgv(t, v, f)
			ocveCheckJSON(t, res.Output, v.editOutput)
			for call, path := range map[string]string{"version probe": f.probeEnv, "run": f.runEnv} {
				env := ocdEnv(t, path)
				for k, sub := range ocdXDG {
					if want := filepath.Join(o.DataDir, sub); env[k] != want {
						t.Errorf("round %d, %s %s: %s = %q, want %q", round, v.version, call, k, env[k], want)
					}
				}
			}
		}
	}
	for i, v := range ocveVersions {
		b, err := os.ReadFile(fakes[i].probes)
		if err != nil {
			t.Fatal(err)
		}
		if string(b) != "probe\n" {
			t.Errorf("%s: probes = %q, want exactly one", v.version, b)
		}
	}
}
