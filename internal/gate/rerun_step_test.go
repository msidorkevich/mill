package gate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/testenv"
)

func grhLogRun(t *testing.T, output string) CmdResult {
	t.Helper()
	path := filepath.Join(t.TempDir(), "gate.log")
	if err := os.WriteFile(path, []byte(output), 0o644); err != nil {
		t.Fatal(err)
	}
	return CmdResult{LogPath: path}
}

func TestRerunStepCountsTestsOrElseCommands(t *testing.T) {
	t.Parallel()
	one := grhLogRun(t, "--- FAIL: TestA (0.00s)\nFAIL\texample.com/a\t0.01s\n")
	two := grhLogRun(t, "--- FAIL: TestA (0.00s)\n--- FAIL: TestB (0.00s)\nFAIL\texample.com/a\t0.01s\n")
	pkg := grhLogRun(t, "FAIL\texample.com/b [build failed]\n")
	other := grhLogRun(t, "boom\n")
	for _, tc := range []struct {
		commands [][]CmdResult
		want     string
	}{
		{[][]CmdResult{{one}}, "re-run of 1 failed test"},
		{[][]CmdResult{{two}, {one}}, "re-run of 3 failed tests"},
		{[][]CmdResult{{one, two}}, "re-run of 2 failed tests"},
		{[][]CmdResult{{other}}, "re-run of 1 failed command"},
		{[][]CmdResult{{two}, {other}}, "re-run of 2 failed commands"},
		{[][]CmdResult{{pkg}, {one}}, "re-run of 2 failed commands"},
		{[][]CmdResult{{one, other}}, "re-run of 1 failed command"},
	} {
		if got := RerunStep(tc.commands); got != tc.want {
			t.Errorf("RerunStep = %q, want %q", got, tc.want)
		}
	}
}

// grhRecord sets an OnRerun on o that collects the steps, failing when its context is done.
func grhRecord(t *testing.T, o *Options, steps *[]string) {
	o.OnRerun = func(ctx context.Context, step string) error {
		if err := ctx.Err(); err != nil {
			t.Errorf("OnRerun(%q) got a done context: %v", step, err)
		}
		*steps = append(*steps, step)
		return nil
	}
}

func TestRerunStepAnnouncedByTriageAroundEachRerun(t *testing.T) {
	t.Parallel()
	// Disjoint failures in the first two runs make triage re-run twice.
	opts := triageCmd(t, `case $n in 1) `+triageGoFail("TestA", "TestB")+`;; 2) `+triageGoFail("TestC")+`;; esac`)
	opts.Label = "my gate"
	var steps []string
	grhRecord(t, &opts, &steps)
	var logs []string
	leftovers := checkLeftovers(func(_ context.Context, step string, g Result) error {
		logs = append(logs, step)
		return nil
	})
	out, err := Check(context.Background(), Request{Options: opts, Leftovers: leftovers, Triage: &Triage{Rerun: true}})
	if err != nil {
		t.Fatal(err)
	}
	if !out.Triage.Gate.Passed {
		t.Fatalf("triage = %+v, want a passing gate (runs %v)", out.Triage, logs)
	}
	want := []string{"re-run of 2 failed tests", "", "re-run of 3 failed tests", ""}
	if !slices.Equal(steps, want) {
		t.Fatalf("steps = %q, want %q", steps, want)
	}
}

func TestRerunStepNotAnnouncedForAPassingGate(t *testing.T) {
	t.Parallel()
	opts := triageCmd(t, `true`)
	var steps []string
	grhRecord(t, &opts, &steps)
	if _, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true}}); err != nil {
		t.Fatal(err)
	}
	if len(steps) != 0 {
		t.Fatalf("steps = %q, want none", steps)
	}
}

func TestRerunStepErrorEndsTheGate(t *testing.T) {
	t.Parallel()
	for _, failAt := range []string{"re-run of 1 failed command", ""} {
		boom := errors.New("boom")
		opts := triageCmd(t, `[ "$n" -ge 2 ]`)
		opts.OnRerun = func(_ context.Context, step string) error {
			if step == failAt {
				return boom
			}
			return nil
		}
		_, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true}})
		if !errors.Is(err, boom) {
			t.Errorf("error at step %q: Check = %v, want %v", failAt, err, boom)
		}
		want := 2
		if failAt != "" {
			want = 1
		}
		if n := triageRuns(t, opts); n != want {
			t.Errorf("error at step %q: command ran %d times, want %d", failAt, n, want)
		}
	}
}

func TestRerunStepLabelsTheRunAndEndsWhenCancelled(t *testing.T) {
	t.Parallel()
	var steps []string
	o := Options{Label: "task 7"}
	grhRecord(t, &o, &steps)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	boom := errors.New("boom")
	err := AnnounceRerun(ctx, o, "re-run of 1 failed test", func(ro Options) error {
		if ro.Label != "task 7 re-run of 1 failed test" {
			t.Errorf("label = %q", ro.Label)
		}
		cancel()
		return boom
	})
	if !errors.Is(err, boom) {
		t.Fatalf("AnnounceRerun = %v, want %v", err, boom)
	}
	if want := []string{"re-run of 1 failed test", ""}; !slices.Equal(steps, want) {
		t.Fatalf("steps = %q, want %q", steps, want)
	}
}

func TestRerunStepGoProfileRerunPrintsTestsAndKeepsFailuresReadable(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for name, text := range map[string]string{
		"go.mod": "module example.com/grh\n\ngo 1.22\n",
		"a_test.go": `package grh

import "testing"

func TestGood(t *testing.T) {}

func TestBad(t *testing.T) { t.Error("bad") }
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	cmd, ok := NarrowCommand(narrowProfileRule(t, "go"), "go test ./...", []TestCase{{Name: "TestGood"}, {Name: "TestBad"}})
	if !ok {
		t.Fatal("the go rule did not narrow")
	}
	g := Run(testenv.HangContext(t), Options{
		Host: host.NewExec(), Dir: dir, Cmds: []string{cmd}, LogDir: t.TempDir(),
		Env:     append(os.Environ(), "GOFLAGS=", "GOWORK=off", "GOPROXY=off", "GOTOOLCHAIN=local"),
		Timeout: 24 * time.Hour, ReapGrace: time.Millisecond, ReapPoll: time.Millisecond,
	})
	c := g.Commands[0]
	b, err := os.ReadFile(c.LogPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range []string{"=== RUN   TestGood", "--- PASS: TestGood"} {
		if !strings.Contains(string(b), line) {
			t.Errorf("log of %q lacks %q:\n%s", cmd, line, b)
		}
	}
	tests, ok, err := FailedTests(c)
	if err != nil || !ok || !slices.Equal(tests, []string{"TestBad"}) {
		t.Fatalf("FailedTests = %v %v %v, want TestBad:\n%s", tests, ok, err, b)
	}
	if got := GoTestExcerpt(string(b), tests, 10); !strings.Contains(got, "a_test.go:7: bad") {
		t.Errorf("excerpt = %q, want the message of TestBad; log:\n%s", got, b)
	}
}
