//go:build e2e

package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/joinrun"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// joinRepo makes a repo with the fan-in goal g1 approved and the one-task goal g2 (rwPlan),
// approved when approve is set. extraCfg is appended to the config.
func joinRepo(t *testing.T, extraCfg string, approve bool) string {
	t.Helper()
	script := `{"tasks": {
  "g1/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `,
  "g2/a": ` + taskSteps(`{"w.txt": "w\n"}`) + `
}}`
	root := goalRepo(t, script, extraCfg)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rwPlan)); r.code != ExitOK {
		t.Fatalf("plan g2: %+v", r)
	}
	if approve {
		if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
			t.Fatalf("approve g2: %+v", r)
		}
	}
	return root
}

// joinHold holds the repository's run lock in-process with scope sc until the test ends.
func joinHold(t *testing.T, root string, sc runlock.Scope) *runlock.Lock {
	t.Helper()
	l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, sc)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Release() })
	return l
}

// joinRequests lists the open goal run requests of run runID.
func joinRequests(t *testing.T, s *store.Store, runID string) []store.GoalRunRequest {
	t.Helper()
	reqs, err := s.GoalRunRequests(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return reqs
}

func TestRunGoalJoinRequestsTheGoalFromAGoalLimitedRun(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "", true)
	s := openTestStore(t, root)
	l := joinHold(t, root, runlock.Scope{Goal: "g1"})

	r := run(t, root, nil, "run", "g2")
	want := fmt.Sprintf("goal g2 requested: the running mill run g1 (pid %d) takes it up and runs it with its own goals; follow it with mill watch", os.Getpid())
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("run g2 while a g1 run holds the lock: %+v\nwant stdout %s", r, want)
	}
	if strings.Contains(r.stdout, "started") {
		t.Errorf("run g2 started work itself:\n%s", r.stdout)
	}
	if reqs := joinRequests(t, s, l.RunID()); len(reqs) != 1 || reqs[0].GoalID != "g2" || reqs[0].RunID != l.RunID() {
		t.Fatalf("requests of run %s = %+v, want one for g2", l.RunID(), reqs)
	}
}

func TestRunGoalJoinRefusedByATaskLimitedRun(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "", true)
	s := openTestStore(t, root)
	l := joinHold(t, root, runlock.Scope{Task: "adhoc/t"})

	r := run(t, root, nil, "run", "g2")
	want := fmt.Sprintf("mill run: a scheduler is already running for this repository (pid %d) for task adhoc/t only; other work runs after it ends; follow it with `mill watch`", os.Getpid())
	if r.code != ExitError || !strings.Contains(r.stderr, want) {
		t.Fatalf("run g2 while a task run holds the lock: %+v\nwant stderr %s", r, want)
	}
	if reqs := joinRequests(t, s, l.RunID()); len(reqs) != 0 {
		t.Errorf("requests = %+v, want none", reqs)
	}
}

func TestRunGoalJoinRefusesADraftGoal(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "", false)
	s := openTestStore(t, root)
	l := joinHold(t, root, runlock.Scope{Goal: "g1"})

	r := run(t, root, nil, "run", "g2")
	want := "mill run: goal g2 is a draft: review it with `mill plan show g2` and approve it with `mill plan approve g2` first"
	if r.code != ExitError || !strings.Contains(r.stderr, want) {
		t.Fatalf("run g2 (draft) while a g1 run holds the lock: %+v\nwant stderr %s", r, want)
	}
	if reqs := joinRequests(t, s, l.RunID()); len(reqs) != 0 {
		t.Errorf("requests = %+v, want none", reqs)
	}
}

func TestRunGoalJoinAgainstAFinishingRunPrintsTheEndingLine(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "", true)
	s := openTestStore(t, root)
	l := joinHold(t, root, runlock.Scope{Goal: "g1"})
	if pending, err := s.CloseGoalRun(context.Background(), l.RunID()); err != nil || len(pending) != 0 {
		t.Fatalf("CloseGoalRun: %v, %+v", pending, err)
	}

	r := run(t, root, nil, "run", "g2")
	want := fmt.Sprintf("mill run: the running mill run g1 (pid %d) is finishing and takes no more goals", os.Getpid())
	if r.code != ExitError || !strings.Contains(r.stderr, want) {
		t.Fatalf("run g2 while the g1 run finishes: %+v\nwant stderr %s", r, want)
	}
	if reqs := joinRequests(t, s, l.RunID()); len(reqs) != 0 {
		t.Errorf("requests = %+v, want none", reqs)
	}
}

func TestAlreadyRunningCountsAJoinedGoal(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "", true)
	joinHold(t, root, runlock.Scope{Goal: "g1", Joined: []string{"g2"}})
	pid := os.Getpid()
	for _, c := range []struct {
		args []string
		want string
	}{
		{[]string{"run", "g2"}, fmt.Sprintf("mill run: a scheduler is already running for this repository (pid %d) for goals g1, g2; it is already running this goal and picks up its new tasks", pid)},
		{[]string{"run"}, fmt.Sprintf("mill run: a scheduler is already running for this repository (pid %d) for goals g1, g2 only; this run starts after it ends", pid)},
	} {
		if r := run(t, root, nil, c.args...); r.code != ExitError || !strings.Contains(r.stderr, c.want) {
			t.Errorf("%v while a g1 + g2 run holds the lock: %+v\nwant stderr %s", c.args, r, c.want)
		}
	}
}

func TestRunGoalJoinStaleRequestIsLoggedNotRun(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "", true)
	s := openTestStore(t, root)
	if _, err := s.RequestGoalRun(context.Background(), "g2", "earlier-run"); err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	if want := "goal g2: request made for an earlier run, not taken; run mill run g2"; !strings.Contains(r.stdout, want) {
		t.Errorf("output lacks %q:\n%s", want, r.stdout)
	}
	if st, _ := statusOf(t, s, "g2/a"); st != store.TaskPending {
		t.Errorf("g2/a = %s, want pending: a stale request is not run", st)
	}
	if reqs := joinRequests(t, s, "earlier-run"); len(reqs) != 0 {
		t.Errorf("stale requests left = %+v, want none", reqs)
	}
}

// Not parallel: it sets runCloseHook, which parallel tests never set.
func TestRunGoalJoinRequestArrivingBeforeTheEndIsRun(t *testing.T) {
	root := joinRepo(t, "", true)
	s := openTestStore(t, root)
	paths := project.PathsAt(root)
	var runID string
	var joined []string
	closes := 0
	runCloseHook = func(id string) {
		closes++
		switch closes {
		case 1:
			// The run's scheduler has polled for the last time: the request comes now.
			runID = id
			o, err := joinrun.Request(context.Background(), s, paths, "g2")
			if err != nil || o.Kind != joinrun.Requested {
				t.Errorf("request g2 before the g1 run ends: %+v, %v", o, err)
			}
		case 2:
			_, sc, _, err := runlock.Holder(paths.RunLock)
			if err != nil {
				t.Error(err)
			}
			joined = sc.Joined
		}
	}
	t.Cleanup(func() { runCloseHook = nil })

	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	for _, want := range []string{"Goal g2 requested; running it.", "g2/a: verified",
		"Done: all tasks are verified, on branches mill/g1/*.", "Done: all tasks are verified, on branches mill/g2/*."} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if st, _ := statusOf(t, s, "g2/a"); st != store.TaskVerified {
		t.Errorf("g2/a = %s, want verified", st)
	}
	if !slices.Equal(joined, []string{"g2"}) {
		t.Errorf("lock joined goals = %v, want [g2]", joined)
	}
	if closes != 2 {
		t.Errorf("close attempts = %d, want 2 (one taking g2, one closing)", closes)
	}
	if reqs := joinRequests(t, s, runID); len(reqs) != 0 {
		t.Errorf("open requests after the run = %+v, want none", reqs)
	}
	if _, err := s.RequestGoalRun(context.Background(), "g2", runID); !errors.Is(err, store.ErrGoalRunClosed) {
		t.Errorf("request for the ended run: %v, want ErrGoalRunClosed", err)
	}
}

// joinWhileWatching runs `mill run g2`, calls act once g2 is published and only watched, and
// stops the run once g1/b is published by it.
func joinWhileWatching(t *testing.T, root string, act func()) result {
	t.Helper()
	s := openTestStore(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	r := rwRun(t, ctx, root, func(ctx context.Context, _ time.Duration) bool {
		if waits++; waits == 1 {
			act()
		}
		if st, _ := statusOf(t, s, "g1/b"); st == store.TaskPublished {
			cancel()
		}
		if hung() {
			t.Error("g1 did not join the run")
			return false
		}
		return rwSleep(ctx)
	}, "run", "g2")
	if st, _ := statusOf(t, s, "g1/b"); r.code != ExitOK || st != store.TaskPublished {
		t.Fatalf("g1/b = %s, want published by the g2 run: %+v", st, r)
	}
	return r
}

func TestRunJoinTakesAGoalApprovedAfterTheWorkEnded(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "publish = \"auto\"\n", true)
	addRemote(t, root)
	s := openTestStore(t, root)
	// g1 is a draft until the g2 run has nothing left to run.
	if err := s.SetGoalStatus(context.Background(), "g1", store.GoalDraft, ""); err != nil {
		t.Fatal(err)
	}
	r := joinWhileWatching(t, root, func() {
		if err := s.SetGoalStatus(context.Background(), "g1", store.GoalApproved, ""); err != nil {
			t.Error(err)
		}
	})
	if want := "goal g1: approved while this run is alive; it joins the run"; !strings.Contains(r.stdout, want) {
		t.Errorf("output lacks %q:\n%s", want, r.stdout)
	}
}

func TestRetryRequestOfAGoalOutsideTheRunJoinsIt(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "publish = \"auto\"\n", true)
	addRemote(t, root)
	s := openTestStore(t, root)
	storetest.SetStatus(t, s, "g1/b", store.TaskBlocked)
	joinWhileWatching(t, root, func() {
		r := run(t, root, nil, "run", "g1", "--retry-blocked")
		if r.code != ExitOK || !strings.Contains(r.stdout, "retry requested:") {
			t.Errorf("run g1 --retry-blocked while a g2 run is alive: %+v", r)
		}
	})
	if reqs := retryRequestsOf(t, s); len(reqs) != 0 {
		t.Errorf("retry requests = %+v, want none left", reqs)
	}
}

// Not parallel: it sets runCloseHook, which parallel tests never set.
func TestRunJoinEndedLineIsOnlyForRequestsAfterTheStop(t *testing.T) {
	for _, late := range []bool{false, true} {
		root := joinRepo(t, "publish = \"auto\"\n", true)
		addRemote(t, root)
		request := func() {
			o, err := joinrun.Request(context.Background(), openTestStore(t, root), project.PathsAt(root), "g1")
			if err != nil || o.Kind != joinrun.Requested {
				t.Errorf("request g1: %+v, %v", o, err)
			}
		}
		if late {
			runCloseHook = func(string) { request() }
			t.Cleanup(func() { runCloseHook = nil })
		}
		ctx, cancel := context.WithCancel(context.Background())
		r := rwRun(t, ctx, root, func(context.Context, time.Duration) bool {
			if !late {
				request()
			}
			cancel()
			return false
		}, "run", "g2")
		cancel()
		if got := strings.Contains(r.stdout, "goal g1: requested, but this run ended before taking it; run mill run g1"); got != late {
			t.Errorf("late %v: ended line printed = %v:\n%s", late, got, r.stdout)
		}
		if got := strings.Contains(r.stdout, "goal g1: requested, but this run was stopped before it could start the goal"); got == late {
			t.Errorf("late %v: stopped line printed = %v:\n%s", late, got, r.stdout)
		}
	}
}

func TestRunGoalJoinWatchRunsAGoalRequestedWhileWatching(t *testing.T) {
	t.Parallel()
	root := joinRepo(t, "publish = \"auto\"\n", true)
	addRemote(t, root)
	s := openTestStore(t, root)
	paths := project.PathsAt(root)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	hung := runwHung(t) // only a hung watch gets this far
	waits, waitsAfter := 0, 0
	var joined []string
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		if waits == 1 {
			// The g2 run only watches now: g2/a is published.
			o, err := joinrun.Request(context.Background(), s, paths, "g1")
			if err != nil || o.Kind != joinrun.Requested {
				t.Errorf("request g1 while the g2 run watches: %+v, %v", o, err)
			}
		}
		if st, _ := statusOf(t, s, "g1/b"); waits > 1 && st == store.TaskPublished {
			if _, sc, _, err := runlock.Holder(paths.RunLock); err == nil {
				joined = sc.Joined
			}
			// The watch went on after g1 ran.
			if waitsAfter++; waitsAfter == 2 {
				cancel()
			}
		}
		if hung() {
			t.Error("the requested goal was not run")
			return false
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, ctx, root, wait, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run g2: %+v", r)
	}
	requested := strings.Index(r.stdout, "Goal g1 requested; running it.")
	if requested < 0 {
		t.Fatalf("output does not say the requested goal runs:\n%s", r.stdout)
	}
	if first := strings.Index(r.stdout, "Watching g2 until it lands"); first < 0 || first > requested {
		t.Errorf("the requested goal did not run while g2 was watched:\n%s", r.stdout)
	}
	for _, id := range []string{"g1/a", "g1/b"} {
		if st, _ := statusOf(t, s, id); st != store.TaskPublished {
			t.Errorf("%s = %s, want published\n%s", id, st, r.stdout)
		}
	}
	// c, stacked on a, is approved and queued until a lands.
	if st, _ := statusOf(t, s, "g1/c"); st != store.TaskVerified {
		t.Errorf("g1/c = %s, want verified (queued to publish)\n%s", st, r.stdout)
	}
	if !slices.Equal(joined, []string{"g1"}) {
		t.Errorf("lock joined goals = %v, want [g1]", joined)
	}
	if !strings.Contains(r.stdout[requested:], "Stopped watching") {
		t.Errorf("the run did not keep watching after the requested goal ran:\n%s", r.stdout)
	}
}
