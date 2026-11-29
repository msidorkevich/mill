package runner

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// ocdXDG maps each XDG variable to its subdirectory of the data directory.
var ocdXDG = map[string]string{
	"XDG_DATA_HOME":   "data",
	"XDG_CONFIG_HOME": "config",
	"XDG_STATE_HOME":  "state",
	"XDG_CACHE_HOME":  "cache",
}

// ocdFake is a fake opencode that dumps the environment of its --version and run calls.
type ocdFake struct {
	bin, probeEnv, runEnv string
}

func ocdWriteFake(t *testing.T) ocdFake {
	t.Helper()
	dir := t.TempDir()
	f := ocdFake{
		bin:      filepath.Join(dir, "opencode"),
		probeEnv: filepath.Join(dir, "probe-env"),
		runEnv:   filepath.Join(dir, "run-env"),
	}
	fixture, err := filepath.Abs(filepath.Join("testdata", "opencode", "v2.4.1-edit.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	script := "#!/bin/sh\n" +
		`if [ "$1" = --version ]; then env > ` + testenv.Quote(f.probeEnv) + "; echo 2.4.1; exit 0; fi\n" +
		"env > " + testenv.Quote(f.runEnv) + "\n" +
		"cat " + testenv.Quote(fixture) + "\n"
	testenv.WriteExecutable(t, f.bin, []byte(script))
	return f
}

// ocdEnv reads a dumped environment.
func ocdEnv(t *testing.T, path string) map[string]string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("fake opencode did not dump its environment: %v", err)
	}
	env := map[string]string{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(l, "="); ok {
			env[k] = v
		}
	}
	return env
}

// ocdReq returns a request whose environment already carries XDG values.
func ocdReq(t *testing.T) Request {
	t.Helper()
	req := opencodeReq(t)
	req.Env = []string{"PATH=" + os.Getenv("PATH")}
	for k, sub := range ocdXDG {
		req.Env = append(req.Env, k+"=/inherited/"+sub)
	}
	return req
}

func TestOpencodeDataDirSetsXDGForProbeAndRun(t *testing.T) {
	t.Parallel()
	f := ocdWriteFake(t)
	o := newTestOpencode(f.bin)
	o.DataDir = filepath.Join(t.TempDir(), "oc")
	if res := runOpencode(t, o, ocdReq(t)); res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	for name, path := range map[string]string{"version probe": f.probeEnv, "run": f.runEnv} {
		env := ocdEnv(t, path)
		for k, sub := range ocdXDG {
			if want := filepath.Join(o.DataDir, sub); env[k] != want {
				t.Errorf("%s: %s = %q, want %q", name, k, env[k], want)
			}
		}
	}
	for _, sub := range ocdXDG {
		if fi, err := os.Stat(filepath.Join(o.DataDir, sub)); err != nil || !fi.IsDir() {
			t.Errorf("directory %s was not created: %v", sub, err)
		}
	}
}

func TestOpencodeDataDirEmptyKeepsInheritedXDG(t *testing.T) {
	t.Parallel()
	f := ocdWriteFake(t)
	if res := runOpencode(t, newTestOpencode(f.bin), ocdReq(t)); res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	for name, path := range map[string]string{"version probe": f.probeEnv, "run": f.runEnv} {
		env := ocdEnv(t, path)
		for k, sub := range ocdXDG {
			if want := "/inherited/" + sub; env[k] != want {
				t.Errorf("%s: %s = %q, want %q", name, k, env[k], want)
			}
		}
	}
}

func TestOpencodeDataDirUnusableFailsWithoutRunning(t *testing.T) {
	t.Parallel()
	f := ocdWriteFake(t)
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	o := newTestOpencode(f.bin)
	o.DataDir = file
	res := runOpencode(t, o, ocdReq(t))
	if res.Status != StatusError || !strings.Contains(res.Error, filepath.Join(file, "data")) ||
		!strings.Contains(res.Error, "fix runner.opencode.data_dir") {
		t.Fatalf("result = %+v, want an error naming the directory and the setting", res)
	}
	for _, p := range []string{f.probeEnv, f.runEnv} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("fake opencode was run (%s): %v", p, err)
		}
	}
}

func TestOpencodeDataEnvEmptyReturnsNil(t *testing.T) {
	t.Parallel()
	env, err := OpencodeDataEnv("")
	if err != nil || env != nil {
		t.Fatalf("OpencodeDataEnv(\"\") = %q, %v; want nil, nil", env, err)
	}
}
