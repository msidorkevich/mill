package gate

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// triageBaseMarker is a file present only in the worktree triageBase creates, so a fake
// command can tell the starting point from the head.
const triageBaseMarker = "at-base"

// triageCmd writes a shell script that counts its runs in $n (1 for the first run) and
// then runs body, and returns gate options running it in a temporary directory. A body
// can test `[ -e at-base ]` to act differently on the starting point.
func triageCmd(t *testing.T, body string) Options {
	t.Helper()
	dir := t.TempDir()
	count := filepath.Join(dir, "count")
	script := filepath.Join(dir, "cmd.sh")
	src := "n=$(cat '" + count + "' 2>/dev/null || echo 0)\nn=$((n+1))\necho $n > '" + count + "'\n" + body + "\n"
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	return checkCmd(t, "sh "+script)
}

// triageRuns returns how often the command of triageCmd options ran.
func triageRuns(t *testing.T, o Options) int {
	t.Helper()
	script := strings.TrimPrefix(o.Cmds[0], "sh ")
	b, err := os.ReadFile(filepath.Join(filepath.Dir(script), "count"))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// triageGoFail is a shell line printing go test output in which tests fail, then failing.
func triageGoFail(tests ...string) string {
	var b strings.Builder
	for _, x := range tests {
		b.WriteString("--- FAIL: " + x + " (0.00s)\\n")
	}
	return "printf -- '" + b.String() + "FAIL\\texample.com/pkg\\t0.01s\\n'; exit 1"
}

// triageBase is a fake BaseDir: it creates a directory holding triageBaseMarker and counts
// its calls and cleanups.
type triageBase struct {
	t        *testing.T
	err      error // returned with a cleanup instead of a directory
	calls    int
	cleanups int
}

func (b *triageBase) dir(context.Context) (string, func(), error) {
	b.calls++
	cleanup := func() { b.cleanups++ }
	if b.err != nil {
		return "", cleanup, b.err
	}
	dir := b.t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, triageBaseMarker), nil, 0o644); err != nil {
		b.t.Fatal(err)
	}
	return dir, cleanup, nil
}

// triageSteps returns a leftover recorder that collects the steps it is called with.
func triageSteps(steps *[]string) LeftoverRecorder {
	return checkLeftovers(func(_ context.Context, step string, _ Result) error {
		*steps = append(*steps, step)
		return nil
	})
}

func TestTriageFlakyCommandPassesOnRerun(t *testing.T) {
	t.Parallel()
	opts := triageCmd(t, `[ "$n" -ge 2 ]`)
	var steps []string
	var gotFlaky []string
	var thenGate Result
	out, err := Check(context.Background(), Request{
		Options:   opts,
		Leftovers: triageSteps(&steps),
		Triage: &Triage{Rerun: true, OnFlaky: func(flaky []string, tests map[string][]string, _ []FlakyRun) error {
			gotFlaky = flaky
			if len(tests) != 0 {
				t.Errorf("flaky tests = %v, want none", tests)
			}
			return nil
		}},
		Then: func(_ context.Context, g Result) error { thenGate = g; return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Result.Passed {
		t.Fatal("the first run passed; the command should fail once")
	}
	if out.Triage == nil || !out.Triage.Gate.Passed {
		t.Fatalf("triage = %+v, want a passing gate", out.Triage)
	}
	if !slices.Equal(gotFlaky, opts.Cmds) || !slices.Equal(out.Triage.Flaky, opts.Cmds) {
		t.Errorf("OnFlaky got %v, outcome flaky %v; want %v", gotFlaky, out.Triage.Flaky, opts.Cmds)
	}
	if !thenGate.Passed {
		t.Error("Then did not get the triaged gate")
	}
	if !slices.Equal(steps, []string{"gate", "triage rerun"}) {
		t.Errorf("leftover steps = %v", steps)
	}
	if !strings.HasPrefix(out.Triage.Gate.Commands[0].LogPath, filepath.Join(opts.LogDir, "rerun")) {
		t.Errorf("re-run log %s is not under %s/rerun", out.Triage.Gate.Commands[0].LogPath, opts.LogDir)
	}
}

func TestTriageDisjointGoTestFailuresGetAThirdRun(t *testing.T) {
	t.Parallel()
	t.Run("a test failing twice is real", func(t *testing.T) {
		t.Parallel()
		opts := triageCmd(t, `case $n in
1) `+triageGoFail("TestA")+`;;
2) `+triageGoFail("TestB")+`;;
*) `+triageGoFail("TestA", "TestC")+`;;
esac`)
		var steps []string
		out, err := Check(context.Background(), Request{
			Options:   opts,
			Leftovers: triageSteps(&steps),
			Triage: &Triage{Rerun: true, OnFlaky: func([]string, map[string][]string, []FlakyRun) error {
				t.Error("OnFlaky called without a flaky command")
				return nil
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if runs := triageRuns(t, opts); runs != 3 {
			t.Errorf("the command ran %d times, want 3", runs)
		}
		tr := out.Triage
		if tr.Gate.Passed || !slices.Equal(tr.Failed, []int{0}) || len(tr.Flaky) != 0 {
			t.Errorf("triage = %+v, want command 0 still failing", tr)
		}
		if !reflect.DeepEqual(tr.RealTests, map[int][]string{0: {"TestA"}}) {
			t.Errorf("real tests = %v, want TestA", tr.RealTests)
		}
		if !slices.Equal(steps, []string{"gate", "triage rerun", "triage rerun 2"}) {
			t.Errorf("leftover steps = %v", steps)
		}
	})
	t.Run("no test failing twice is flaky", func(t *testing.T) {
		t.Parallel()
		opts := triageCmd(t, `case $n in
1) `+triageGoFail("TestA")+`;;
2) `+triageGoFail("TestB")+`;;
esac`)
		var gotTests map[string][]string
		out, err := Check(context.Background(), Request{
			Options: opts,
			Triage: &Triage{Rerun: true, OnFlaky: func(_ []string, tests map[string][]string, _ []FlakyRun) error {
				gotTests = tests
				return nil
			}},
		})
		if err != nil {
			t.Fatal(err)
		}
		want := map[string][]string{opts.Cmds[0]: {"TestA", "TestB"}}
		if !out.Triage.Gate.Passed || !reflect.DeepEqual(gotTests, want) || !reflect.DeepEqual(out.Triage.FlakyTests, want) {
			t.Errorf("triage = %+v, OnFlaky tests %v; want a pass with flaky tests %v", out.Triage, gotTests, want)
		}
	})
}

func TestTriageReportsAFailureOnTheStartingPoint(t *testing.T) {
	t.Parallel()
	opts := triageCmd(t, "echo broken; exit 1")
	base := &triageBase{t: t}
	var steps []string
	out, err := Check(context.Background(), Request{
		Options:   opts,
		Leftovers: triageSteps(&steps),
		Triage:    &Triage{Rerun: true, CheckBase: true, BaseDir: base.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	tr := out.Triage
	if tr.BaseErr != nil {
		t.Fatalf("base error: %v", tr.BaseErr)
	}
	if len(tr.Base.Commands) != 1 || tr.Base.Commands[0].Passed() || tr.Base.Commands[0].Cmd != opts.Cmds[0] {
		t.Errorf("base = %+v, want the command failing there", tr.Base)
	}
	if !strings.HasPrefix(tr.Base.Commands[0].LogPath, filepath.Join(opts.LogDir, "base")) {
		t.Errorf("base log %s is not under %s/base", tr.Base.Commands[0].LogPath, opts.LogDir)
	}
	if len(tr.TestComparisons) != 0 {
		t.Errorf("go test comparisons = %v, want none for output that is not go test", tr.TestComparisons)
	}
	if !slices.Equal(steps, []string{"gate", "triage rerun", "triage base"}) {
		t.Errorf("leftover steps = %v", steps)
	}
	if base.calls != 1 || base.cleanups != 1 {
		t.Errorf("BaseDir calls %d, cleanups %d; want 1 and 1", base.calls, base.cleanups)
	}
}

func TestTriageComparesGoTestsWithTheStartingPoint(t *testing.T) {
	t.Parallel()
	opts := triageCmd(t, `if [ -e `+triageBaseMarker+` ]; then `+triageGoFail("TestB", "TestC")+`; fi
`+triageGoFail("TestA", "TestB"))
	base := &triageBase{t: t}
	out, err := Check(context.Background(), Request{
		Options: opts,
		Triage:  &Triage{CheckBase: true, BaseDir: base.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]TestComparison{0: {
		Head: []string{"TestA", "TestB"}, Base: []string{"TestB", "TestC"},
		HeadOnly: []string{"TestA"}, BaseOnly: []string{"TestC"}, Shared: []string{"TestB"},
	}}
	if !reflect.DeepEqual(out.Triage.TestComparisons, want) {
		t.Errorf("go tests = %+v, want %+v", out.Triage.TestComparisons, want)
	}
}

func TestTriageCleansUpTheBaseWorktreeOnEveryPath(t *testing.T) {
	t.Parallel()
	t.Run("base worktree not created", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("no starting point")
		base := &triageBase{t: t, err: boom}
		out, err := Check(context.Background(), Request{
			Options: triageCmd(t, "exit 1"),
			Triage:  &Triage{CheckBase: true, BaseDir: base.dir},
		})
		if err != nil {
			t.Fatal(err)
		}
		if !errors.Is(out.Triage.BaseErr, boom) {
			t.Errorf("base error = %v, want %v", out.Triage.BaseErr, boom)
		}
		if base.cleanups != 1 {
			t.Errorf("cleanups = %d, want 1", base.cleanups)
		}
	})
	t.Run("leftover record fails on base", func(t *testing.T) {
		t.Parallel()
		boom := errors.New("store down")
		base := &triageBase{t: t}
		_, err := Check(context.Background(), Request{
			Options: triageCmd(t, "exit 1"),
			Leftovers: checkLeftovers(func(_ context.Context, step string, _ Result) error {
				if step == "triage base" {
					return boom
				}
				return nil
			}),
			Triage: &Triage{CheckBase: true, BaseDir: base.dir},
		})
		if !errors.Is(err, boom) {
			t.Errorf("err = %v, want %v", err, boom)
		}
		if base.calls != 1 || base.cleanups != 1 {
			t.Errorf("BaseDir calls %d, cleanups %d; want 1 and 1", base.calls, base.cleanups)
		}
	})
	t.Run("interrupted on base", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		started := filepath.Join(t.TempDir(), "started")
		opts := triageCmd(t, `if [ -e `+triageBaseMarker+` ]; then touch '`+started+`'; sleep 5; fi; exit 1`)
		base := &triageBase{t: t}
		go func() {
			if checkWaitFile(started) {
				cancel()
			}
		}()
		_, err := Check(ctx, Request{
			Options: opts,
			Triage:  &Triage{CheckBase: true, BaseDir: base.dir},
		})
		if err != nil {
			t.Fatal(err)
		}
		if base.calls != 1 || base.cleanups != 1 {
			t.Errorf("BaseDir calls %d, cleanups %d; want 1 and 1", base.calls, base.cleanups)
		}
	})
}

func TestTriageTakesNoSecondSlot(t *testing.T) {
	t.Parallel()
	s := checkStore(t)
	opts := triageCmd(t, `[ "$n" -ge 2 ] || exit 1; [ -e `+triageBaseMarker+` ] || exit 1`)
	base := &triageBase{t: t}
	var steps []string
	out, err := Check(context.Background(), Request{
		Options: opts,
		Slot:    checkSlot(s, "g1/task"),
		Triage: &Triage{Rerun: true, CheckBase: true, BaseDir: func(ctx context.Context) (string, func(), error) {
			if checkSlotFree(t, s) {
				t.Error("triage ran without the gate's slot held")
			}
			steps = append(steps, "triage")
			return base.dir(ctx)
		}},
		Then: func(context.Context, Result) error {
			steps = append(steps, "then")
			return nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	// Re-run and base run both ran inside the gate's only slot.
	if len(out.Triage.Base.Commands) != 1 {
		t.Errorf("base = %+v, want the command run on the starting point", out.Triage.Base)
	}
	if !slices.Equal(steps, []string{"triage", "then"}) {
		t.Errorf("steps = %v, want triage before then", steps)
	}
	if !checkSlotFree(t, s) {
		t.Error("the slot is still held after Check")
	}
}

func TestTriageSwitchesOff(t *testing.T) {
	t.Parallel()
	t.Run("no rerun, no base", func(t *testing.T) {
		t.Parallel()
		opts := triageCmd(t, "exit 1")
		out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{}})
		if err != nil {
			t.Fatal(err)
		}
		if runs := triageRuns(t, opts); runs != 1 {
			t.Errorf("the command ran %d times, want 1", runs)
		}
		if !reflect.DeepEqual(out.Triage.Gate, out.Result) || !slices.Equal(out.Triage.Failed, []int{0}) {
			t.Errorf("triage = %+v, want the gate unchanged with command 0 failing", out.Triage)
		}
	})
	t.Run("base without rerun", func(t *testing.T) {
		t.Parallel()
		opts := triageCmd(t, "exit 1")
		base := &triageBase{t: t}
		out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{CheckBase: true, BaseDir: base.dir}})
		if err != nil {
			t.Fatal(err)
		}
		if runs := triageRuns(t, opts); runs != 2 {
			t.Errorf("the command ran %d times, want 2 (gate and base)", runs)
		}
		if base.calls != 1 || len(out.Triage.Base.Commands) != 1 {
			t.Errorf("BaseDir calls %d, base %+v; want one base run", base.calls, out.Triage.Base)
		}
	})
	t.Run("rerun without base", func(t *testing.T) {
		t.Parallel()
		opts := triageCmd(t, "exit 1")
		out, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{Rerun: true}})
		if err != nil {
			t.Fatal(err)
		}
		if runs := triageRuns(t, opts); runs != 2 {
			t.Errorf("the command ran %d times, want 2 (gate and re-run)", runs)
		}
		if len(out.Triage.Base.Commands) != 0 || out.Triage.BaseErr != nil {
			t.Errorf("base = %+v, %v; want no base run", out.Triage.Base, out.Triage.BaseErr)
		}
	})
	t.Run("CheckBase needs BaseDir", func(t *testing.T) {
		t.Parallel()
		opts := triageCmd(t, "exit 1")
		_, err := Check(context.Background(), Request{Options: opts, Triage: &Triage{CheckBase: true}})
		if err == nil || !strings.Contains(err.Error(), "BaseDir") {
			t.Errorf("err = %v, want one naming BaseDir", err)
		}
		if runs := triageRuns(t, opts); runs != 0 {
			t.Errorf("the command ran %d times, want 0", runs)
		}
	})
}

func TestTriageRunsOnlyOnAFailedGate(t *testing.T) {
	t.Parallel()
	base := &triageBase{t: t}
	out, err := Check(context.Background(), Request{
		Options: triageCmd(t, "exit 0"),
		Triage:  &Triage{Rerun: true, CheckBase: true, BaseDir: base.dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	if out.Triage != nil || base.calls != 0 {
		t.Errorf("triage = %+v, BaseDir calls %d; want no triage on a passing gate", out.Triage, base.calls)
	}
}
