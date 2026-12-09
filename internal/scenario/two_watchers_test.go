package scenario

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/approvalq"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// scnTwoWatcherSeeds pin the two-watcher scenario: each seed picks how the scheduler's drain
// and the keeper pass meet (scnTwoWatcherOrder) and whether the scheduler still holds the
// task's claim from running it.
var scnTwoWatcherSeeds = []int64{1, 2, 3, 4, 5, 6}

// scnTwoWatcherOrder names how seed orders the two watchers: the scheduler's drain runs inside
// the keeper pass (at its fetch, after the pass started), before it, or after it.
func scnTwoWatcherOrder(seed int64) (order string, schedulerHolds bool) {
	return []string{"inside", "before", "after"}[seed%3], (seed/3)%2 == 0
}

// schedulerDrain drains the approval queue for task id as `mill run`'s auto-publish does: under
// the scheduler's claimer, holding the task's claim from running it when holds is set.
func (w *world) schedulerDrain(id string, holds bool) error {
	ctx := context.Background()
	c := store.NewClaimer("run")
	if holds {
		if err := w.s.ClaimTasks(ctx, c, []string{id}); err != nil {
			return fmt.Errorf("the scheduler claims %s: %w", id, err)
		}
	}
	wk := &claimwork.Worker{Store: w.s, Claimer: c, Out: &w.out, Cfg: w.cfg, Paths: w.paths, Host: w.host, Who: "run", Verb: "rebased"}
	res, err := approvalq.Drain(ctx, approvalq.Options{Store: w.s, Cfg: w.cfg, Worker: wk, Goal: w.goal, TaskIDs: []string{id}, Out: &w.out})
	if holds {
		err = errors.Join(err, w.s.ReleaseClaims(ctx, c, []string{id}))
	}
	w.record("schedulerDrain", res, err)
	return err
}

// TestScenarioTwoWatchersPublishQueuedTaskOnce races a keeper pass and the scheduler's drain
// on one approved task (e, made verified and unpublished again): it is gated and
// pushed by one of them only, ends published, and keeps the commit it was published at.
func TestScenarioTwoWatchersPublishQueuedTaskOnce(t *testing.T) {
	for _, seed := range scnTwoWatcherSeeds {
		order, holds := scnTwoWatcherOrder(seed)
		t.Run(fmt.Sprintf("seed=%d/%s/holds=%v", seed, order, holds), func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			w := scnWorld(t)
			// e (no dependencies) is verified and approved again with nothing published: one
			// task both watchers find in the approval queue.
			e, err := w.id("e")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.git(w.bare, "update-ref", "-d", "refs/heads/"+publish.ReviewRef(e)); err != nil {
				t.Fatal(err)
			}
			if err := w.s.UnpublishBranch(ctx, e); err != nil {
				t.Fatal(err)
			}
			storetest.SetStatus(t, w.s, e, store.TaskVerified)
			if err := w.s.ApproveTask(ctx, e, 0); err != nil {
				t.Fatal(err)
			}
			before, err := w.events()
			if err != nil {
				t.Fatal(err)
			}
			from := before[len(before)-1].Seq
			switch order {
			case "inside":
				w.mu.Lock()
				w.armed, w.armedErr, w.armedRan = func() error { return w.schedulerDrain(e, holds) }, nil, false
				w.mu.Unlock()
				w.scnDo(t, w.keeperPass())
			case "before":
				w.scnDo(t, w.schedulerDrain(e, holds))
				w.scnDo(t, w.keeperPass())
			case "after":
				w.scnDo(t, w.keeperPass())
				w.scnDo(t, w.schedulerDrain(e, holds))
			}
			report := func(v ...string) {
				t.Helper()
				t.Fatalf("%s\noutput:\n%s\nstderr:\n%s", scnReport(seed, w.steps, v), w.out.String(), w.errs.String())
			}
			evs, err := w.events()
			if err != nil {
				t.Fatal(err)
			}
			if v := w.scnCheck(evs, nil, w.scnTreeReader()); len(v) > 0 {
				report(v...)
			}
			var v []string
			counts := map[string]int{}
			for _, ev := range evs {
				if ev.TaskID == e && ev.Seq > from {
					counts[ev.Kind]++
				}
			}
			if counts["task-published"] != 1 {
				v = append(v, fmt.Sprintf("%s was published %d times, want once", e, counts["task-published"]))
			}
			if counts["task-blocked"] != 0 {
				v = append(v, fmt.Sprintf("%s was blocked %d times, want never", e, counts["task-blocked"]))
			}

			task, err := w.s.GetTask(ctx, e)
			if err != nil {
				t.Fatal(err)
			}
			if task.Status != store.TaskPublished {
				v = append(v, fmt.Sprintf("%s is %s (%s), want published", e, task.Status, task.Reason))
			}
			br, err := w.s.GetBranch(ctx, e)
			if err != nil {
				t.Fatal(err)
			}
			remote, err := w.git(w.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(e))
			if err != nil || br.PublishedSHA == "" || strings.TrimSpace(remote) != br.PublishedSHA {
				v = append(v, fmt.Sprintf("%s's published commit is %q, the remote review branch is at %q (%v); want both the same", e, br.PublishedSHA, remote, err))
			}
			if len(v) > 0 {
				report(v...)
			}
		})
	}
}
