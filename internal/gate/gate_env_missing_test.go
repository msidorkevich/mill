package gate

import (
	"context"
	"os"
	"slices"
	"testing"
)

// envMissingOpts is triageCmd with a PATH whose first entries are known.
func envMissingOpts(t *testing.T, body string) Options {
	t.Helper()
	o := triageCmd(t, body)
	var env []string
	for _, kv := range o.Env {
		if len(kv) < 5 || kv[:5] != "PATH=" {
			env = append(env, kv)
		}
	}
	o.Env = append(env, "PATH=/mill-test/a::/mill-test/b:"+os.Getenv("PATH"))
	return o
}

func TestGateEnvMissingCommandIsNotRerunOrCheckedOnBase(t *testing.T) {
	t.Parallel()
	first := pathHead([]string{"PATH=" + os.Getenv("PATH")})[0]
	cases := []struct {
		name, body string
	}{
		{"exit 127", `echo "sh: gotool: command not found" >&2; exit 127`},
		{"command not found with exit 1", `echo "sh: gotool: command not found" >&2; exit 1`},
		{"zsh style", `echo "zsh: command not found: gotool" >&2; exit 2`},
		{"dash style not found", `echo "sh: 1: gotool: not found" >&2; exit 1`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			opts := envMissingOpts(t, tc.body)
			base := &triageBase{t: t}
			out, err := Check(context.Background(), Request{
				Options: opts,
				Triage:  &Triage{Rerun: true, CheckBase: true, BaseDir: base.dir},
			})
			if err != nil {
				t.Fatal(err)
			}
			if out.Triage == nil || out.Triage.EnvMissing == nil {
				t.Fatalf("triage = %+v, want an environment failure", out.Triage)
			}
			em := out.Triage.EnvMissing
			want := []string{"/mill-test/a", "/mill-test/b", first}
			if em.Cmd != opts.Cmds[0] || em.Program != "gotool" || !slices.Equal(em.PathHead, want) {
				t.Errorf("EnvMissing = %+v, want cmd %q, program gotool, path head %v", *em, opts.Cmds[0], want)
			}
			if n := triageRuns(t, opts); n != 1 {
				t.Errorf("the command ran %d times, want once", n)
			}
			if base.calls != 0 {
				t.Errorf("the starting point was set up %d times, want never", base.calls)
			}
			if out.Triage.Gate.Passed {
				t.Error("the gate passed")
			}
		})
	}
}

func TestGateEnvMissingExit127WithoutMessageNamesCommandProgram(t *testing.T) {
	t.Parallel()
	opts := envMissingOpts(t, `exit 127`)
	out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true}})
	if err != nil {
		t.Fatal(err)
	}
	if out.Triage == nil || out.Triage.EnvMissing == nil || out.Triage.EnvMissing.Program != "sh" {
		t.Fatalf("triage = %+v, want an environment failure naming sh", out.Triage)
	}
	if n := triageRuns(t, opts); n != 1 {
		t.Errorf("the command ran %d times, want once", n)
	}
}

func TestGateEnvMissingRealFailureIsTriagedAsBefore(t *testing.T) {
	t.Parallel()
	opts := envMissingOpts(t, `echo "--- FAIL: TestX (0.00s)"; echo "open x: no such file"; exit 1`)
	base := &triageBase{t: t}
	out, err := Check(context.Background(), Request{
		Options: opts,
		Triage:  &Triage{Rerun: true, CheckBase: true, BaseDir: base.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Triage == nil || out.Triage.EnvMissing != nil {
		t.Fatalf("triage = %+v, want an ordinary failure", out.Triage)
	}
	if n := triageRuns(t, opts); n != 3 {
		t.Errorf("the command ran %d times, want 3 (gate, re-run, starting point)", n)
	}
	if base.calls != 1 {
		t.Errorf("the starting point was set up %d times, want once", base.calls)
	}
}

func TestCommandProgramSkipsEnvAssignments(t *testing.T) {
	t.Parallel()
	for cmd, want := range map[string]string{
		"make check":                     "make",
		"GOFLAGS=-count=1 CGO=0 go test": "go",
		"  A_1=x  gotool --flag=1":       "gotool",
		"A=1":                            "",
		"":                               "",
		"./scripts/check.sh":             "./scripts/check.sh",
	} {
		if got := CommandProgram(cmd); got != want {
			t.Errorf("CommandProgram(%q) = %q, want %q", cmd, got, want)
		}
	}
}
