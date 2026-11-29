//go:build unix

package host

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// tickingWorker is a worker that appends to tick in its directory every few milliseconds
// until it is killed, so a worker left running after Wait shows up as a changing file.
var tickingWorker = []string{"/bin/sh", "-c", "while :; do echo x >> tick; sleep 0.005; done"}

// dirSnapshot records the name, size and modification time of every file under dir.
func dirSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.Walk(dir, func(p string, fi os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		snap[p] = fmt.Sprintf("%s mtime %s size %d", fi.Mode(), fi.ModTime().Format(time.RFC3339Nano), fi.Size())
		return nil
	})
	if err != nil {
		t.Fatalf("snapshot %s: %v", dir, err)
	}
	return snap
}

// assertNoLateWrites fails when any file under dirs is created, removed or changed within
// the next 300ms, polling every millisecond.
func assertNoLateWrites(t *testing.T, dirs ...string) {
	t.Helper()
	snapshot := func() map[string]string {
		all := map[string]string{}
		for _, d := range dirs {
			maps.Copy(all, dirSnapshot(t, d))
		}
		return all
	}
	before := snapshot()
	deadline := time.Now().Add(300 * time.Millisecond)
	for time.Now().Before(deadline) {
		after := snapshot()
		for p, s := range after {
			if b, ok := before[p]; !ok {
				t.Fatalf("%s appeared after Wait returned", p)
			} else if b != s {
				t.Fatalf("%s changed after Wait returned: %s -> %s", p, b, s)
			}
		}
		for p := range before {
			if _, ok := after[p]; !ok {
				t.Fatalf("%s disappeared after Wait returned", p)
			}
		}
		time.Sleep(time.Millisecond)
	}
}

// assertGroupGone fails when any process, zombie or not, is left in process group pgid.
func assertGroupGone(t *testing.T, pgid int) {
	t.Helper()
	pids, err := GroupMembers(pgid)
	if err != nil {
		t.Fatal(err)
	}
	if len(pids) != 0 {
		t.Fatalf("worker process group %d still has pids %v after Wait reported the attempt lost", pgid, pids)
	}
}

func TestTmuxLostWindowLeavesNoWorkerAndNoLateWrites(t *testing.T) {
	t.Parallel()
	tm, _, fake := fakeTmux(t)
	run := t.TempDir()
	h, err := tm.Start(context.Background(), ProcSpec{Argv: tickingWorker, Dir: run, Env: []string{"PATH=/usr/bin:/bin"},
		StdoutPath: filepath.Join(run, "out"), StderrPath: filepath.Join(run, "err"), LogDir: run})
	if err != nil {
		t.Fatal(err)
	}
	waitFileContains(t, filepath.Join(run, "tick"), "x")
	// The operator closes the window: tmux no longer lists it, but the wrapper runs on.
	if err := os.WriteFile(filepath.Join(fake, "windows"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ex, err, _ := waitHerdrResult(t, h)
	if err == nil || !strings.Contains(err.Error(), "tmux window @1") || !ex.Signaled {
		t.Fatalf("Wait = %+v, %v, want a lost attempt naming the window", ex, err)
	}
	assertGroupGone(t, h.PID())
	assertNoLateWrites(t, run, fake)
}

func TestHerdrLostTabLeavesNoWorkerAndNoLateWrites(t *testing.T) {
	t.Parallel()
	hh, _, fake := fakeHerdr(t, "")
	hh.Poll, hh.Grace = time.Millisecond, 200*time.Millisecond
	run := t.TempDir()
	h, err := hh.Start(context.Background(), ProcSpec{Argv: tickingWorker, Dir: run, Env: []string{"PATH=/usr/bin:/bin"},
		StdoutPath: filepath.Join(run, "out"), StderrPath: filepath.Join(run, "err"), LogDir: run})
	if err != nil {
		t.Fatal(err)
	}
	waitFileContains(t, filepath.Join(run, "tick"), "x")
	// Closing the tab kills the wrapper running in it; the worker's own group runs on.
	if err := KillGroup(waitForPID(t, filepath.Join(fake, "wrapper.pid"))); err != nil {
		t.Fatal(err)
	}
	ex, err, _ := waitHerdrResult(t, h)
	if err == nil || !strings.Contains(err.Error(), "was closed or killed") || !ex.Signaled {
		t.Fatalf("Wait = %+v, %v, want a lost attempt", ex, err)
	}
	assertGroupGone(t, h.PID())
	assertNoLateWrites(t, run, fake)
}
