package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rssHangMS is the delay of g1/a's implementer: longer than any test binary runs, so its fake
// Run returns only when the run's context ends.
const rssHangMS = 1 << 40

// rssHang is a task whose implementer blocks until its context ends, then would write file.
func rssHang(file string) string {
	return `{"implementer": [{"delay_ms": ` + strconv.Itoa(rssHangMS) + `, "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"` + file + `": "x\n"}}],
           "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`
}

// rssScript is the fan-in script with g1/a's and g1/b's implementers blocked until their
// context ends.
func rssScript() string {
	return `{"tasks": {
  "g1/a": ` + rssHang("a.txt") + `,
  "g1/b": ` + rssHang("b.txt") + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `
}}`
}

// rssImplementers counts task's implementer attempts and how many of them are running.
func rssImplementers(t *testing.T, s *store.Store, task string) (n, running int) {
	t.Helper()
	atts, err := s.Attempts(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range atts {
		if a.Role == string(store.RoleImplementer) {
			n++
			if a.Status == store.AttemptRunning {
				running++
			}
		}
	}
	return n, running
}

func TestRunStoppedBySignalLogsItAndLeavesTheTaskPending(t *testing.T) {
	t.Parallel()
	for _, sig := range []syscall.Signal{syscall.SIGTERM, syscall.SIGHUP} {
		name := signalName(sig)
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := goalRepo(t, rssScript(), "")
			s := openTestStore(t, root)

			ctx, cancel := context.WithCancelCause(testenv.HangContext(t))
			defer cancel(nil)
			out := &syncBuffer{}
			var errb syncBuffer
			ended := make(chan struct{})
			done := make(chan int, 1)
			go func() {
				defer close(ended)
				done <- Run(ctx, Env{Stdout: out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}, []string{"run", "g1"})
			}()
			end := testenv.End{What: "the first mill run returned", C: ended}
			flkWaitFor(t, "g1/a's and g1/b's implementer attempts to run", out, end, func() bool {
				_, a := rssImplementers(t, s, "g1/a")
				_, b := rssImplementers(t, s, "g1/b")
				return a == 1 && b == 1
			})

			cancel(SignalError{Signal: sig})
			code := testenv.Receive(t, "the stopped mill run to return", done)
			want := "run stopped by " + name + "; interrupted attempts start again on the next run, uncounted"
			if n := strings.Count(out.String(), want); n != 1 {
				t.Fatalf("run output (exit %d) holds %q %d times, want once:\n%s\nstderr:\n%s", code, want, n, out, &errb)
			}
			for _, id := range []string{"g1/a", "g1/b"} {
				if tk, err := s.GetTask(context.Background(), id); err != nil || tk.Status != store.TaskPending {
					t.Fatalf("%s after the stopped run = %+v, err = %v, want pending", id, tk, err)
				}
			}
			// No new work started after the cancel: g1/c, which waits on g1/a, never ran.
			if n, _ := rssImplementers(t, s, "g1/c"); n != 0 {
				t.Errorf("g1/c has %d implementer attempts after the stopped run, want none", n)
			}

			// The next run, with max_attempts 1 and an agent that finishes, runs g1/a and g1/b
			// again and verifies the goal: the interrupted attempts were not counted.
			if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(fanInScript(`{"a.txt": "a\n"}`)), 0o644); err != nil {
				t.Fatal(err)
			}
			if _, err := gitx.CommitAll(context.Background(), root, "finishing script"); err != nil {
				t.Fatal(err)
			}
			if r := groupBRun(t, root, "run", "g1", "--no-watch"); r.code != ExitOK {
				t.Fatalf("second run = %d, want %d: %+v", r.code, ExitOK, r)
			}
			for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
				if tk, err := s.GetTask(context.Background(), id); err != nil || tk.Status != store.TaskVerified {
					t.Errorf("%s after the second run = %+v, err = %v, want verified", id, tk, err)
				}
			}
		})
	}
}
