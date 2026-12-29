package cli

import (
	"bytes"
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// rwrRun runs `mill run` with watching enabled, the given keep wait, a merge timer that checks
// again after a millisecond (so the run's own record is written all the time) and clock now.
func rwrRun(t *testing.T, ctx context.Context, root string, wait func(context.Context, time.Duration) bool, now func() time.Time, args ...string) result {
	t.Helper()
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, MergeWait: func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) },
		Now: now, RunWatch: true}
	code := Run(ctx, env, args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// rwrRow names one keeper watch row: the store may give a new row the id of a removed one, so
// a row is its id and its owner.
type rwrRow struct {
	id    int64
	owner string
}

func rwrRowOf(w store.KeeperWatch) rwrRow { return rwrRow{w.ID, w.Owner} }

// rwrWatch returns row r of ws; ok is false when there is none.
func rwrWatch(ws []store.KeeperWatch, r rwrRow) (store.KeeperWatch, bool) {
	for _, w := range ws {
		if rwrRowOf(w) == r {
			return w, true
		}
	}
	return store.KeeperWatch{}, false
}

// rwrTaskStatus returns the status of task id in root.
func rwrTaskStatus(t *testing.T, root, id string) string {
	t.Helper()
	task, err := openTestStore(t, root).GetTask(context.Background(), id)
	if err != nil {
		t.Fatalf("read task %s: %v", id, err)
	}
	return task.Status
}

// TestRunWatchResumeKeepsRunRecordAndRecordsResumedGoalOnFreshRow: the run's goal is watched,
// its task blocks (the goal leaves the watch), is retried and published again, and the run's
// passes go on. The run's own record stays live throughout; the per-goal record of the first
// watch is stopped as not watched and never written again; the resumed goal has one fresh live
// per-goal record whose pass times advance; and no write hits a missing row.
func TestRunWatchResumeKeepsRunRecordAndRecordsResumedGoalOnFreshRow(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	hung := runwHung(t) // only a hung watch gets this far
	var mu sync.Mutex
	phase := 0
	var own, first, fresh rwrRow  // the run's record, the first per-goal record, the resumed one
	var stopped store.KeeperWatch // the first per-goal record as it was stopped
	var freshEnded time.Time      // the last pass end seen on the resumed record
	advanced := 0                 // the passes of the resumed record seen to advance
	wait := func(ctx context.Context, d time.Duration) bool {
		mu.Lock()
		defer mu.Unlock()
		if hung() {
			t.Errorf("the run hung in phase %d", phase)
			return false
		}
		s := openTestStore(t, root)
		ws, err := s.KeeperWatches(context.Background())
		if err != nil {
			t.Error(err)
			return false
		}
		if phase > 0 {
			if w, ok := rwrWatch(ws, own); !ok || !w.StoppedAt.IsZero() || w.Command != "run" {
				t.Errorf("phase %d: the run's record %+v = %+v (present %v), want a live mill run record", phase, own, w, ok)
				return false
			}
		}
		if phase >= 2 {
			// The stopped record may be removed by the start of the fresh one, never written.
			if w, ok := rwrWatch(ws, first); ok && (!w.PassStartedAt.Equal(stopped.PassStartedAt) ||
				!w.PassEndedAt.Equal(stopped.PassEndedAt) || w.StopReason != watchNotWatched) {
				t.Errorf("phase %d: record %+v stopped as not watched = %+v, was %+v when it stopped", phase, first, w, stopped)
				return false
			}
		}
		switch phase {
		case 0: // the goal is watched: the run's record and the per-goal record of g2
			if len(ws) != 2 || ws[1].PassEndedAt.IsZero() {
				break // the first pass has not ended yet
			}
			for _, w := range ws {
				if w.Command != "run" || w.GoalID != "g2" || !w.StoppedAt.IsZero() {
					t.Errorf("watch = %+v, want a live mill run record of g2", w)
					return false
				}
			}
			own, first = rwrRowOf(ws[0]), rwrRowOf(ws[1])
			if err := s.SetTaskStatus(context.Background(), "g2/a", store.TaskBlocked, "", "blocked by the test"); err != nil {
				t.Error(err)
				return false
			}
			phase = 1
		case 1: // the goal left the watch: its record stopped, the run's record live
			w, ok := rwrWatch(ws, first)
			if !ok {
				t.Errorf("record %+v of g2 vanished while the goal was out of the watch: %+v", first, ws)
				return false
			}
			if w.StoppedAt.IsZero() {
				break
			}
			if w.StopReason != watchNotWatched {
				t.Errorf("record of g2 = %+v, want stopped as %q", w, watchNotWatched)
				return false
			}
			stopped = w
			if err := s.RetryTask(context.Background(), "g2/a"); err != nil {
				t.Error(err)
				return false
			}
			phase = 2
		case 2: // the goal is back: one fresh live per-goal record covers it
			if rwrTaskStatus(t, root, "g2/a") != store.TaskPublished {
				break
			}
			var live []store.KeeperWatch
			for _, w := range ws {
				if rwrRowOf(w) != own && w.GoalID == "g2" && w.StoppedAt.IsZero() {
					live = append(live, w)
				}
			}
			if len(live) != 1 {
				break // not back in the watch yet
			}
			if rwrRowOf(live[0]) == first || live[0].PassEndedAt.IsZero() {
				t.Errorf("per-goal record after the resume = %+v, want a fresh record (not %+v) with an ended pass", live[0], first)
				return false
			}
			fresh, freshEnded = rwrRowOf(live[0]), live[0].PassEndedAt
			phase = 3
		case 3: // each pass advances the fresh record's pass times
			w, ok := rwrWatch(ws, fresh)
			if !ok || !w.StoppedAt.IsZero() {
				t.Errorf("resumed record %+v = %+v (present %v), want it live", fresh, w, ok)
				return false
			}
			if !w.PassEndedAt.After(freshEnded) {
				t.Errorf("resumed record's pass end = %s after a pass, want later than %s", w.PassEndedAt, freshEnded)
				return false
			}
			freshEnded = w.PassEndedAt
			if advanced++; advanced == 2 {
				mergeReview(t, forge(t, bare), "g2/a")
				phase = 4
			}
		}
		return rwSleep(ctx)
	}
	r := rwrRun(t, context.Background(), root, wait, cwrNewClock().now, "run", "g2")
	mu.Lock()
	defer mu.Unlock()
	if r.code != ExitOK || phase != 4 {
		t.Fatalf("run ended in phase %d: %+v", phase, r)
	}
	if strings.Contains(r.stderr, "no such watch") {
		t.Errorf("run stderr = %q, want no write to a missing watch row", r.stderr)
	}
	ws := cwrWatches(t, root)
	if w, ok := rwrWatch(ws, own); !ok || w.StopReason != watchRunEnded {
		t.Errorf("run's record after the run = %+v (present %v), want stopped as %q", w, ok, watchRunEnded)
	}
	if w, ok := rwrWatch(ws, fresh); !ok || w.StopReason != watchLanded {
		t.Errorf("resumed record after the run = %+v (present %v), want stopped as %q", w, ok, watchLanded)
	}
}
