package gate

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// narrowOpts returns gate options running checkCmd and then checks, the checks first.
func narrowOpts(t *testing.T, checkCmd string, checks ...string) Options {
	o := opts(t, append([]string{checkCmd}, checks...)...)
	o.NarrowFirst = len(checks)
	return o
}

func TestSkippedCommandNeverPasses(t *testing.T) {
	t.Parallel()
	if (CmdResult{Cmd: "make check", Skipped: true}).Passed() {
		t.Fatal("a skipped command counted as passed")
	}
}

func TestNarrowFirstSkipsOtherCommandsWhenATaskCheckFails(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	checkCmd := "touch '" + ran + "'"
	o := narrowOpts(t, checkCmd, "echo bad; exit 1", "true")
	r := Run(context.Background(), o)
	if r.Passed {
		t.Fatalf("gate passed with a failing task check: %+v", r)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("check_cmd ran (err %v)", err)
	}
	if len(r.Commands) != 3 {
		t.Fatalf("commands = %+v", r.Commands)
	}
	c := r.Commands[0]
	if c.Cmd != checkCmd || !c.Skipped || c.Exit != -1 || c.Error != SkippedReason || c.Passed() || c.LogPath != "" {
		t.Fatalf("check_cmd result = %+v", c)
	}
	if c := r.Commands[1]; c.Cmd != "echo bad; exit 1" || c.Exit != 1 || c.Skipped || filepath.Base(c.LogPath) != "gate-2.log" {
		t.Fatalf("failing check = %+v", c)
	}
	// Every task check runs, even after one failed.
	if c := r.Commands[2]; !c.Passed() || filepath.Base(c.LogPath) != "gate-3.log" {
		t.Fatalf("passing check = %+v", c)
	}
	if want := "failed: echo bad; exit 1; skipped: " + checkCmd; r.Reason != want {
		t.Fatalf("reason = %q, want %q", r.Reason, want)
	}
	if _, err := os.Stat(filepath.Join(o.LogDir, "gate-1.log")); !os.IsNotExist(err) {
		t.Fatalf("a log was written for the skipped command (err %v)", err)
	}
}

func TestNarrowFirstRunsTaskChecksFirstAndKeepsLogNumbers(t *testing.T) {
	t.Parallel()
	order := filepath.Join(t.TempDir(), "order")
	o := narrowOpts(t, "echo check_cmd >> '"+order+"'", "echo check >> '"+order+"'")
	r := Run(context.Background(), o)
	if !r.Passed || r.Reason != "" {
		t.Fatalf("result = %+v", r)
	}
	b, err := os.ReadFile(order)
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != "check\ncheck_cmd\n" {
		t.Fatalf("run order = %q, want the task check first", b)
	}
	for i, c := range r.Commands {
		if c.Cmd != o.Cmds[i] {
			t.Fatalf("command %d = %q, want %q (Cmds order)", i, c.Cmd, o.Cmds[i])
		}
		if want := filepath.Join(o.LogDir, "gate-"+strconv.Itoa(i+1)+".log"); c.LogPath != want {
			t.Fatalf("log of command %d = %s, want %s", i, c.LogPath, want)
		}
	}
}

func TestNarrowFirstGatePassesOnlyIfCheckCmdPasses(t *testing.T) {
	t.Parallel()
	r := Run(context.Background(), narrowOpts(t, "exit 3", "true"))
	if r.Passed || r.Commands[0].Exit != 3 || r.Commands[0].Skipped || r.Reason != "failed: exit 3" {
		t.Fatalf("result = %+v", r)
	}
}

func TestNarrowFirstZeroRunsEveryCommand(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	r := Run(context.Background(), opts(t, "touch '"+ran+"'", "exit 1"))
	if r.Passed || slices.ContainsFunc(r.Commands, func(c CmdResult) bool { return c.Skipped }) {
		t.Fatalf("result = %+v", r)
	}
	if _, err := os.Stat(ran); err != nil {
		t.Fatalf("the first command did not run: %v", err)
	}
}

func TestNarrowFirstSkippedCommandsAreNeitherRerunNorBaseChecked(t *testing.T) {
	t.Parallel()
	ran := filepath.Join(t.TempDir(), "ran")
	o := narrowOpts(t, "touch '"+ran+"'", "exit 1")
	base := &triageBase{t: t}
	out, err := Check(context.Background(), Request{
		Options: o,
		Triage: &Triage{Rerun: true, CheckBase: true, BaseDir: base.dir, OnFlaky: func([]string, map[string][]string, []FlakyRun) error {
			t.Error("OnFlaky called for a failing check")
			return nil
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(ran); !os.IsNotExist(err) {
		t.Fatalf("the skipped command ran during triage (err %v)", err)
	}
	tr := out.Triage
	if tr == nil || tr.Gate.Passed || len(tr.Flaky) != 0 || !slices.Equal(tr.Failed, []int{1}) || len(tr.Unstarted) != 0 {
		t.Fatalf("triage = %+v", tr)
	}
	if len(tr.Base.Commands) != 1 || tr.Base.Commands[0].Cmd != "exit 1" {
		t.Fatalf("base run = %+v, want only the task check", tr.Base)
	}
	if c := tr.Gate.Commands[0]; !c.Skipped || c.Passed() {
		t.Fatalf("triaged check_cmd = %+v", c)
	}
	if !strings.Contains(tr.Gate.Reason, "skipped: touch") {
		t.Fatalf("reason = %q", tr.Gate.Reason)
	}
}

func TestNarrowFirstFlakyTaskCheckRunsSkippedCommandsInTheSameGate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		exit   string // check_cmd's exit
		passed bool
		runs   int // how often check_cmd ran
		failed []int
		steps  []string
	}{
		{name: "passes", exit: "0", passed: true, runs: 1, steps: []string{"gate", "triage rerun", "triage skipped"}},
		{name: "fails", exit: "1", passed: false, runs: 2, failed: []int{0}, steps: []string{"gate", "triage rerun", "triage skipped", "triage rerun"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			check := triageCmd(t, `[ "$n" -ge 2 ]`).Cmds[0]
			runs := filepath.Join(t.TempDir(), "runs")
			checkCmd := "echo x >> '" + runs + "'; exit " + tc.exit
			o := narrowOpts(t, checkCmd, check)
			var steps []string
			var flaky [][]string
			out, err := Check(context.Background(), Request{
				Options:   o,
				Leftovers: triageSteps(&steps),
				Triage: &Triage{Rerun: true, OnFlaky: func(f []string, _ map[string][]string, _ []FlakyRun) error {
					flaky = append(flaky, f)
					return nil
				}},
			})
			if err != nil {
				t.Fatal(err)
			}
			if out.Result.Passed || !out.Result.Commands[0].Skipped {
				t.Fatalf("gate = %+v, want check_cmd skipped at first", out.Result)
			}
			tr := out.Triage
			if tr == nil || tr.Gate.Passed != tc.passed {
				t.Fatalf("triage = %+v, want passed=%v", tr, tc.passed)
			}
			b, err := os.ReadFile(runs)
			if err != nil {
				t.Fatalf("check_cmd never ran: %v", err)
			}
			if n := strings.Count(string(b), "x"); n != tc.runs {
				t.Fatalf("check_cmd ran %d time(s), want %d", n, tc.runs)
			}
			if !slices.Equal(tr.Flaky, []string{check}) || len(flaky) != 1 || !slices.Equal(flaky[0], []string{check}) {
				t.Fatalf("flaky = %v, OnFlaky got %v; want only the task check", tr.Flaky, flaky)
			}
			if !slices.Equal(tr.Failed, tc.failed) {
				t.Fatalf("failed = %v, want %v", tr.Failed, tc.failed)
			}
			if !slices.Equal(steps, tc.steps) {
				t.Fatalf("leftover steps = %v, want %v", steps, tc.steps)
			}
			c := tr.Gate.Commands[0]
			if c.Skipped || c.Cmd != checkCmd {
				t.Fatalf("triaged check_cmd = %+v", c)
			}
			if tc.passed {
				// It ran in the gate's own log directory, numbered by its position.
				if want := filepath.Join(o.LogDir, "gate-1.log"); c.LogPath != want {
					t.Fatalf("check_cmd log = %s, want %s", c.LogPath, want)
				}
			} else if tr.Gate.Reason != "failed: "+checkCmd {
				t.Fatalf("reason = %q", tr.Gate.Reason)
			}
		})
	}
}
