package cli

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
)

// owLock takes root's run lock as a scheduler (`mill run`) does, for goal ("" for every goal),
// and releases it when the test ends unless the returned release ran first.
func owLock(t *testing.T, root, goal string) (release func()) {
	t.Helper()
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: goal})
	if err != nil {
		t.Fatal(err)
	}
	done := false
	release = func() {
		if done {
			return
		}
		done = true
		if err := l.Release(); err != nil {
			t.Error(err)
		}
	}
	t.Cleanup(release)
	return release
}

func TestKeepWatchDefersToRunningScheduler(t *testing.T) {
	t.Parallel()
	root := needsRepo(t) // g1/b is published
	owLock(t, root, "g1")
	stop := func(context.Context, time.Duration) bool { return false }
	want := fmt.Sprintf("already watched by mill run (pid %d)\n", os.Getpid())
	for _, args := range [][]string{{"keep", "--watch"}, {"keep", "g1", "--watch"}, {"keep", "--watch", "--combined"}} {
		r := rwRun(t, context.Background(), root, stop, args...)
		if r.code != ExitOK || r.stdout != want {
			t.Errorf("%s = %+v, want exit 0 and stdout %q", strings.Join(args, " "), r, want)
		}
	}
	ws, err := openTestStore(t, root).KeeperWatches(context.Background())
	if err != nil || len(ws) != 0 {
		t.Errorf("watches = %+v, %v; want none recorded", ws, err)
	}
}

func TestKeepWatchIgnoresTaskScopedRunLock(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Task: "g1/a"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := l.Release(); err != nil {
			t.Error(err)
		}
	})
	stop := func(context.Context, time.Duration) bool { return false }
	r := rwRun(t, context.Background(), root, stop, "keep", "--watch")
	if r.code != ExitOK || strings.Contains(r.stdout, "already watched") {
		t.Fatalf("keep --watch = %+v, want a pass", r)
	}
}

func TestRunningKeepWatchStopsWhenSchedulerStarts(t *testing.T) {
	t.Parallel()
	for name, args := range map[string][]string{"every goal": {"keep", "--watch"}, "one goal": {"keep", "g1", "--watch"}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
			addRemote(t, root)
			waits := 0
			// A scheduler starts while the watch waits for its next pass.
			wait := func(context.Context, time.Duration) bool {
				waits++
				if waits == 1 {
					owLock(t, root, "")
				}
				return waits < 3
			}
			r := rwRun(t, context.Background(), root, wait, args...)
			want := fmt.Sprintf("mill run (pid %d) took over the watch of this repository; mill keep --watch stops\n", os.Getpid())
			if r.code != ExitOK || !strings.HasSuffix(r.stdout, want) {
				t.Fatalf("keep --watch = %+v, want exit 0 ending with %q", r, want)
			}
			if waits != 1 {
				t.Errorf("the watch waited %d times, want it to stop before its second pass", waits)
			}
			ws, err := openTestStore(t, root).KeeperWatches(context.Background())
			if err != nil || len(ws) == 0 {
				t.Fatalf("watches = %+v, %v; want the stopped watch", ws, err)
			}
			for _, w := range ws {
				if w.Live || w.StopReason != watchTakenOver {
					t.Errorf("watch %+v: want stopped for %q", w, watchTakenOver)
				}
			}
		})
	}
}
