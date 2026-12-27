package cli

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// stallCheckInterval is how often a run checks whether it has made progress.
const stallCheckInterval = time.Minute

// runStallAfter is how long a run prints nothing before it says what it waits on, and how
// long it waits before saying it again.
const runStallAfter = 30 * time.Minute

// startStallReport prints, when out has had no write for runStallAfter, one line saying what
// the run waits on, and again after each further runStallAfter without output. The line is
// not progress: it does not move the time of the last write. The returned stop ends the
// report and waits for it.
func startStallReport(ctx context.Context, env Env, s *store.Store, out *lockedWriter) (stop func()) {
	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		lastReport := time.Time{}
		for env.stallWait(ctx, stallCheckInterval) {
			now := env.now()
			quiet := now.Sub(out.lastWrite())
			if quiet < runStallAfter || (!lastReport.IsZero() && now.Sub(lastReport) < runStallAfter) {
				continue
			}
			lastReport = now
			line := fmt.Sprintf("mill run: no progress for %s; waiting on: %s\n", quiet.Round(time.Minute), stallWaitingOn(ctx, s, os.Getpid()))
			if _, err := out.writeQuiet([]byte(line)); err != nil {
				fmt.Fprintf(env.Stderr, "mill run: print the stall report: %v\n", err)
			}
		}
	}()
	return func() {
		cancel()
		wg.Wait()
	}
}

// stallWaitingOn lists the tasks process pid claims with status and phase, the keeper watch
// steps of the process and the running keeper work; a part that cannot be read says so.
func stallWaitingOn(ctx context.Context, s *store.Store, pid int) string {
	var parts []string
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		parts = append(parts, fmt.Sprintf("claimed tasks unreadable (%v)", err))
	}
	var ids []string
	for id, c := range claims {
		if c.PID == pid {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	for _, id := range ids {
		t, err := s.GetTask(ctx, id)
		if err != nil {
			parts = append(parts, fmt.Sprintf("task %s (unreadable: %v)", id, err))
			continue
		}
		what := t.Status
		phase := t.Phase
		if phase == "" {
			phase = claims[id].MovePhase
		}
		if phase != "" {
			what += ", " + phase
		}
		parts = append(parts, fmt.Sprintf("task %s (%s)", id, what))
	}
	watches, err := s.KeeperWatches(ctx)
	if err != nil {
		parts = append(parts, fmt.Sprintf("keeper watch unreadable (%v)", err))
	}
	for _, w := range watches {
		if w.PID != pid || !w.StoppedAt.IsZero() || w.Step == "" {
			continue
		}
		p := "keeper watch step " + w.Step
		if w.WaitsOn != "" {
			p += " waits on " + w.WaitsOn
		}
		parts = append(parts, p)
	}
	work, err := s.KeeperWorkQueue(ctx)
	if err != nil {
		parts = append(parts, fmt.Sprintf("keeper work unreadable (%v)", err))
	}
	for _, w := range work {
		if w.State == store.KeeperWorkRunning {
			parts = append(parts, fmt.Sprintf("keeper work %s on %s", w.Kind, w.TaskID))
		}
	}
	if len(parts) == 0 {
		return "nothing claimed"
	}
	return strings.Join(parts, "; ")
}
