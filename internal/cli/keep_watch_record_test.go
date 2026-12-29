package cli

import (
	"bytes"
	"context"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// cwrClock is a clock that moves one second forward on every reading.
type cwrClock struct {
	mu sync.Mutex
	t  time.Time
}

func cwrNewClock() *cwrClock {
	return &cwrClock{t: time.Date(2026, 12, 8, 9, 0, 0, 0, time.UTC)}
}

func (c *cwrClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(time.Second)
	return c.t
}

// cwrRun runs mill in root with the given keep wait and clock.
func cwrRun(t *testing.T, ctx context.Context, root string, wait func(context.Context, time.Duration) bool, now func() time.Time, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, Now: now, RunWatch: true}
	code := Run(ctx, env, args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// cwrWatches lists the keeper watches stored for root.
func cwrWatches(t *testing.T, root string) []store.KeeperWatch {
	t.Helper()
	ws, err := openTestStore(t, root).KeeperWatches(context.Background())
	if err != nil {
		t.Fatalf("KeeperWatches: %v", err)
	}
	return ws
}

// cwrOnly returns the one keeper watch stored for root.
func cwrOnly(t *testing.T, root string) store.KeeperWatch {
	t.Helper()
	ws := cwrWatches(t, root)
	if len(ws) != 1 {
		t.Fatalf("keeper watches = %+v, want one", ws)
	}
	return ws[0]
}

func TestWatchRecordKeepRecordsEachPass(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	clock := cwrNewClock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var ended []time.Time
	wait := func(ctx context.Context, d time.Duration) bool {
		w := cwrOnly(t, root)
		if w.PassRunning || !w.StoppedAt.IsZero() {
			t.Errorf("during the wait: watch = %+v, want a finished pass of a running watch", w)
		}
		if w.GoalID != "g1" || w.Command != "keep" || w.PassError != "" {
			t.Errorf("watch = %+v, want goal g1 of command keep without error", w)
		}
		if !w.PassStartedAt.Before(w.PassEndedAt) {
			t.Errorf("pass started %s, ended %s; want start before end", w.PassStartedAt, w.PassEndedAt)
		}
		if !slices.Contains(w.Actions, "checked merges") {
			t.Errorf("actions = %q, want \"checked merges\"", w.Actions)
		}
		if !w.NextPassAt.Equal(w.PassEndedAt.Add(10 * time.Second)) {
			t.Errorf("next pass at %s, want pass end %s + 10s", w.NextPassAt, w.PassEndedAt)
		}
		ended = append(ended, w.PassEndedAt)
		if len(ended) == 2 {
			cancel()
			return false
		}
		return true
	}
	r := cwrRun(t, ctx, root, wait, clock.now, "keep", "g1", "--watch", "--interval", "10s")
	if r.code != ExitOK {
		t.Fatalf("keep --watch: %+v", r)
	}
	if len(ended) != 2 || !ended[0].Before(ended[1]) {
		t.Errorf("pass ends seen in the waits = %v, want two passes, one per loop", ended)
	}
	w := cwrOnly(t, root)
	if w.StopReason != "interrupted" || w.StoppedAt.IsZero() {
		t.Errorf("watch = %+v, want stopped as interrupted", w)
	}
}

func TestWatchRecordCancelDuringWaitStopsAsInterrupted(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	wait := func(ctx context.Context, d time.Duration) bool {
		cancel()
		<-ctx.Done()
		return false
	}
	r := cwrRun(t, ctx, root, wait, cwrNewClock().now, "keep", "--watch", "--interval", "10s")
	if r.code != ExitOK {
		t.Fatalf("keep --watch: %+v", r)
	}
	// The watch of every goal also records one watch per watched goal (g2); check the unscoped one.
	ws := cwrWatches(t, root)
	i := slices.IndexFunc(ws, func(w store.KeeperWatch) bool { return w.GoalID == "" })
	if i < 0 {
		t.Fatalf("keeper watches = %+v, want an unscoped one", ws)
	}
	w := ws[i]
	if w.GoalID != "" || w.StopReason != "interrupted" || w.StoppedAt.IsZero() || w.PassEndedAt.IsZero() {
		t.Errorf("watch = %+v, want an unscoped watch stopped as interrupted after its pass", w)
	}
}

func TestWatchRecordFailedPassStoresErrorAndStops(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	wait := func(ctx context.Context, d time.Duration) bool {
		t.Error("the watch waited after a failed pass")
		return false
	}
	once := cwrRun(t, context.Background(), root, nil, nil, "keep", "nope")
	watched := cwrRun(t, context.Background(), root, wait, cwrNewClock().now, "keep", "nope", "--watch", "--interval", "10s")
	if watched.code != ExitError || watched.code != once.code || watched.stderr != once.stderr || watched.stdout != once.stdout {
		t.Fatalf("keep nope --watch = %+v, want the code and output of keep nope %+v", watched, once)
	}
	w := cwrOnly(t, root)
	if !strings.Contains(w.PassError, `unknown goal "nope"`) || !strings.Contains(watched.stderr, w.PassError) {
		t.Errorf("pass error = %q, want the printed error of %q", w.PassError, watched.stderr)
	}
	if w.StopReason != "pass failed" || w.StoppedAt.IsZero() || !w.NextPassAt.IsZero() {
		t.Errorf("watch = %+v, want stopped as pass failed with no next pass", w)
	}
}

func TestWatchRecordRunWatchStopsWhenLanded(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		if waits == 1 {
			w := cwrGoalRecord(t, root)
			if w.Command != "run" || w.GoalID != "g2" || !slices.Contains(w.Actions, "checked merges") ||
				!w.NextPassAt.Equal(w.PassEndedAt.Add(time.Minute)) {
				t.Errorf("watch during the wait = %+v, want a finished pass of run's watch of g2", w)
			}
			mergeReview(t, forge(t, bare), "g2/a")
		}
		if hung() {
			t.Error("the run kept watching after the review branch was merged")
			return false
		}
		return rwSleep(ctx)
	}
	r := cwrRun(t, context.Background(), root, wait, cwrNewClock().now, "run", "g2")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Landed: g2") {
		t.Fatalf("run: %+v", r)
	}
	w := cwrGoalRecord(t, root)
	if w.Command != "run" || w.GoalID != "g2" || w.StopReason != "landed" || w.StoppedAt.IsZero() ||
		!w.NextPassAt.IsZero() || w.PassEndedAt.IsZero() {
		t.Errorf("watch = %+v, want run's watch of g2 stopped as landed", w)
	}
}

// cwrGoalRecord returns the per-goal record of a `mill run <goal>` in root: of the two records
// stored, the second, after the run's own record made at its start.
func cwrGoalRecord(t *testing.T, root string) store.KeeperWatch {
	t.Helper()
	ws := cwrWatches(t, root)
	if len(ws) != 2 {
		t.Fatalf("keeper watches = %+v, want the run's record and its record of the goal", ws)
	}
	return ws[1]
}

func TestWatchRecordSingleKeepRecordsNothing(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	if r := run(t, root, nil, "keep"); r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	if ws := cwrWatches(t, root); len(ws) != 0 {
		t.Errorf("keeper watches = %+v, want none after a single keep", ws)
	}
}
