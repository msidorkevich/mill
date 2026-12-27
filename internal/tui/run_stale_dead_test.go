//go:build unix

package tui

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/runlock"
)

// deadLock leaves a lock file of pid 777 that no process holds, last written at a fixed time.
func deadLock(t *testing.T, r *actRig) time.Time {
	t.Helper()
	path := r.m.opts.Paths.RunLock
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("777\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.Local)
	if err := os.Chtimes(path, at, at); err != nil {
		t.Fatal(err)
	}
	return at
}

func staleDeadSelect(t *testing.T, r *actRig, extra needs.Item) {
	t.Helper()
	items := append(actItems(), extra)
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll())
	press(r.m, "tab", "tab")
	for range len(r.m.needs.items) {
		if _, it := r.m.needs.selected(); it.Kind == extra.Kind {
			return
		}
		press(r.m, "down")
	}
	t.Fatalf("no %s item in the Needs you pane", extra.Kind)
}

func TestRunStaleItemTextShownInHeader(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	items := append(actItems(), needs.Item{Kind: needs.KindRunStale, What: "the run (pid 9) uses an older mill; restart it"})
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll())
	if lines := dashLines(r.m); !strings.Contains(r.m.View(), "the run (pid 9) uses an older mill; restart it") {
		t.Errorf("header lacks the run-stale text:\n%s", strings.Join(lines, "\n"))
	}
}

func TestRunStoppedItemListedAndRStartsRun(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	staleDeadSelect(t, r, needs.Item{Kind: needs.KindRunStopped, GoalID: "g1", Title: "Actions", What: "the run stopped", Command: "mill run g1", Key: "R"})
	if v := screen(r.m); !strings.Contains(v, "the run stopped") {
		t.Errorf("Needs you lacks the run-stopped item:\n%s", v)
	}
	drain(r.m, press(r.m, "R"))
	got := detachedStarts(r.f)
	if len(got) != 1 || strings.Join(got[0].Args, " ") != "run g1" {
		t.Errorf("detached starts = %+v, want one of run g1", got)
	}
}

func TestDeadRunNoticeNamesStartedAndPreviousRun(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	at := deadLock(t, r)
	drain(r.m, press(r.m, "S"))
	want := fmt.Sprintf("started mill run (pid %d); the previous run (pid 777) stopped at %s", FakeDetachedPID, at.Format(deadTimeFormat))
	if v := screen(r.m); !strings.Contains(v, want) {
		t.Errorf("screen lacks %q:\n%s", want, v)
	}
}

func TestDeadRunNoticeOnFailedStartShowsError(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	deadLock(t, r)
	r.f.Script(FakeResult{StartErr: errors.New("boom")}, "run")
	drain(r.m, press(r.m, "S"))
	if v := screen(r.m); !strings.Contains(v, "boom") || !strings.Contains(v, "pid 777") {
		t.Errorf("screen lacks the start error and the dead run:\n%s", v)
	}
	if got := detachedStarts(r.f); len(got) != 1 {
		t.Errorf("detached starts = %+v, want one failed attempt", got)
	}
}

func TestDeadRunLiveHolderBlocksStartAndIsNamed(t *testing.T) {
	t.Parallel()
	r := scopeSetup(t)
	scopeHold(t, r, runlock.Scope{Goal: "g99"})
	drain(r.m, press(r.m, "S"))
	if got := detachedStarts(r.f); len(got) != 0 {
		t.Errorf("detached starts = %+v, want none", got)
	}
	if v := screen(r.m); !strings.Contains(v, "mill run g99") || !strings.Contains(v, "holds the run lock") {
		t.Errorf("screen does not say what holds the lock:\n%s", v)
	}
}
