//go:build unix

package keeper

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// cclSleepEnv turns the test binary into a long sleep. macOS hides the environment of Apple
// platform binaries such as /bin/sleep from ps, so the tests run a copy of the test binary
// named sleep instead. Once running it creates the file named in cclReadyEnv.
const (
	cclSleepEnv = "MILL_TEST_CCL_SLEEP"
	cclReadyEnv = "MILL_TEST_CCL_READY"
)

func init() {
	if os.Getenv(cclSleepEnv) != "1" {
		return
	}
	if err := os.WriteFile(os.Getenv(cclReadyEnv), nil, 0o644); err != nil {
		os.Stderr.WriteString("ccl sleep helper: " + err.Error() + "\n")
		os.Exit(127)
	}
	time.Sleep(300 * time.Second)
	os.Exit(0)
}

// cclCheck returns a check command that leaves a process named sleep running in a new
// process group, waits until it runs, and then runs tail.
func cclCheck(t *testing.T, tail string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(t.TempDir(), "sleep")
	if os.Link(exe, bin) != nil {
		src, err := os.Open(exe)
		if err != nil {
			t.Fatal(err)
		}
		defer src.Close()
		dst, err := os.OpenFile(bin, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := io.Copy(dst, src); err != nil {
			t.Fatal(err)
		}
		if err := dst.Close(); err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	// Each run waits for a ready file of its own, named after its shell's pid, so it exits
	// only once its own process is up and leaves exactly that one behind. The wait uses shell
	// builtins only; it gives up when the process died or the test's directory is gone.
	ready := testenv.Quote(filepath.Join(dir, "ready")) + ".$$"
	return "ccl_ready=" + ready + "; rm -f \"$ccl_ready\"; " + cclSleepEnv + "=1 " + cclReadyEnv + "=\"$ccl_ready\" " +
		testenv.PgrunPrefix() + " " + testenv.Quote(bin) + " 300 >/dev/null 2>&1 & ccl_pid=$!; " +
		"while [ ! -e \"$ccl_ready\" ]; do " +
		"if [ ! -d " + testenv.Quote(dir) + " ] || ! kill -0 \"$ccl_pid\" 2>/dev/null; then exit 1; fi; done; " + tail
}

// cclEvents returns every leftover_killed event with its decoded data.
func cclEvents(t *testing.T, e *combinedEnv) ([]store.Event, []map[string]any) {
	t.Helper()
	all, err := e.o.Store.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var evs []store.Event
	var data []map[string]any
	for _, ev := range all {
		if ev.Kind != "leftover_killed" {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		evs, data = append(evs, ev), append(data, d)
	}
	return evs, data
}

// cclAssert checks that probe 1 logged and recorded its leftover at least min times, and
// that every leftover_killed event names goalID and taskID. A failed probe is re-run, and a
// slow machine can fail a green one, so the tests never depend on the exact number of runs.
func cclAssert(t *testing.T, e *combinedEnv, check, goalID, taskID string, min int) {
	t.Helper()
	line := "combined check: probe 1: killed 1 leftover process(es) started by the gate: sleep\n"
	if n := strings.Count(e.out.String(), line); n < min {
		t.Fatalf("log has %q %d times, want at least %d:\n%s", line, n, min, e.out)
	}
	evs, data := cclEvents(t, e)
	var first int
	for i, ev := range evs {
		d := data[i]
		cmds, _ := d["commands"].([]any)
		if ev.GoalID != goalID || ev.TaskID != taskID || d["role"] != "gate" || d["phase"] != "combined check" ||
			d["cmd"] != check || !slices.Equal(cmds, []any{"sleep"}) {
			t.Fatalf("event goal = %q task = %q data = %v, want goal %q task %q", ev.GoalID, ev.TaskID, d, goalID, taskID)
		}
		if d["probe"] == float64(1) {
			first++
		}
	}
	if first < min {
		t.Fatalf("leftover_killed events of probe 1 = %d, want at least %d: %v", first, min, data)
	}
}

func TestCombinedLeftoverIsLoggedAndRecordedUnderCombined(t *testing.T) {
	t.Parallel()
	check := cclCheck(t, "true")
	e := combinedSetup(t, check, []string{"a", "b"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil || !res.Passed {
		t.Fatalf("Combined = %+v, %v, want green\nlog:\n%s", res, err, e.out)
	}
	cclAssert(t, e, check, "", "combined", 1)
}

func TestCombinedLeftoverEventNamesTheOnlyGoal(t *testing.T) {
	t.Parallel()
	check := cclCheck(t, "true")
	e := combinedSetup(t, check, []string{"a", "b"}, nil)
	e.o.Goal = e.goal
	res, err := Combined(context.Background(), e.o)
	if err != nil || !res.Passed {
		t.Fatalf("Combined = %+v, %v, want green\nlog:\n%s", res, err, e.out)
	}
	cclAssert(t, e, check, e.goal, "", 1)
}

func TestCombinedLeftoverOfARerunIsLoggedAndRecorded(t *testing.T) {
	t.Parallel()
	// The check fails every time, so the first probe runs it and then re-runs it.
	check := cclCheck(t, "false")
	e := combinedSetup(t, check, []string{"a", "b"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil || res.Passed {
		t.Fatalf("Combined = %+v, %v, want red\nlog:\n%s", res, err, e.out)
	}
	// The first run and the re-run each leave a process behind.
	cclAssert(t, e, check, "", "combined", 2)
	out := e.out.String()
	rerun := strings.Index(out, "combined check: probe 1: re-running")
	if rerun < 0 || !strings.Contains(out[rerun:], "combined check: probe 1: killed 1 leftover process(es) started by the gate: sleep\n") {
		t.Fatalf("log lacks the re-run's leftover line:\n%s", out)
	}
}

func TestCombinedLeftoverRecordingFailureIsAWarning(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	if err := e.o.Store.Close(); err != nil {
		t.Fatal(err)
	}
	// A closed store fails only the recording here; a whole check could not run on it.
	c := &combined{Options: e.o, res: &CombinedResult{Probes: 1}}
	c.leftovers(context.Background(), gate.Result{Commands: []gate.CmdResult{{Cmd: "check", Leftover: []string{"sleep"}}}})
	for _, want := range []string{
		"combined check: probe 1: killed 1 leftover process(es) started by the gate: sleep",
		"combined check: probe 1: warning: could not record the killed leftover processes:",
	} {
		if !strings.Contains(e.out.String(), want) {
			t.Fatalf("log lacks %q:\n%s", want, e.out)
		}
	}
}
