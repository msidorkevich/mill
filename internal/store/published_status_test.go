package store

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// spsStatuses are the published statuses.
var spsStatuses = []string{TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable}

// spsEach runs f in a parallel subtest for each published status.
func spsEach(t *testing.T, f func(t *testing.T, status string)) {
	t.Helper()
	for _, st := range spsStatuses {
		t.Run(st, func(t *testing.T) {
			t.Parallel()
			f(t, st)
		})
	}
}

func TestRestackAndFlakyHoldsKeepTheExactPublishedStatus(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		ctx := context.Background()
		s := newStore(t)
		fixerReturnApproved(t, s, "restack", status, "sha")
		fixerReturnApproved(t, s, "flaky", status, "sha")
		if err := s.BlockRestack(ctx, "restack", status, "conflict"); err != nil {
			t.Fatal(err)
		}
		d := GateFlakyBlockedData{Commands: []string{"c"}, Phase: "sync", Head: "head-flaky"}
		if err := s.HoldFlaky(ctx, "flaky", status, "flaky", d); err != nil {
			t.Fatal(err)
		}
		for _, id := range []string{"restack", "flaky"} {
			tk := fixerReturnGet(t, s, id)
			if tk.Status != TaskBlocked || tk.RestackBlockedFrom != status || !tk.Approved {
				t.Errorf("%s = %s restack_from=%q approved=%v; want blocked, %s, approved",
					id, tk.Status, tk.RestackBlockedFrom, tk.Approved, status)
			}
			if err := s.SetTaskStatus(ctx, id, tk.RestackBlockedFrom, "", ""); err != nil {
				t.Fatal(err)
			}
			if tk := fixerReturnGet(t, s, id); tk.Status != status || !tk.Approved {
				t.Errorf("%s restored = %s approved=%v; want %s, approved", id, tk.Status, tk.Approved, status)
			}
		}
	})
}

func TestApproveRefusesEveryPublishedStatus(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		s := newStore(t)
		verifiedTask(t, s, "a")
		storeSeedStatus(t, s, "a", status)
		err := s.ApproveTask(context.Background(), "a", 1)
		if err == nil || !strings.Contains(err.Error(), "is "+status+", not verified: published tasks are never queued") {
			t.Fatalf("ApproveTask = %v; want the refusal for published tasks naming %s", err, status)
		}
		if tk := fixerReturnGet(t, s, "a"); tk.Status != status || tk.Approved {
			t.Errorf("a = %s approved=%v; want %s, not approved", tk.Status, tk.Approved, status)
		}
	})
}

func TestRecoverInterruptedRestoresTheExactPublishedStatusOfAKilledFixer(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		ctx := context.Background()
		s := claimStore(t, map[int]bool{fixerReturnDeadPID: true})
		fixerReturnApproved(t, s, "a", status, "sha-a")
		before, err := s.GetBranch(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		fixerReturnKilled(t, s, "a")
		if tk := fixerReturnGet(t, s, "a"); tk.Status != TaskRunning || tk.ReturnStatus != status {
			t.Fatalf("a while the fixer runs = %s return_status=%q; want running, %s", tk.Status, tk.ReturnStatus, status)
		}
		if _, _, err := s.RecoverInterrupted(ctx, nil); err != nil {
			t.Fatal(err)
		}
		if tk := fixerReturnGet(t, s, "a"); tk.Status != status || tk.ReturnStatus != "" {
			t.Errorf("a = %s return_status=%q; want %s with none", tk.Status, tk.ReturnStatus, status)
		}
		assertApproved(t, s, "a", 1)
		if evs := eventsOfKind(t, s, "a", "task-recovered"); len(evs) != 1 || evs[0]["status"] != status {
			t.Errorf("task-recovered events = %+v; want one with status %s", evs, status)
		}
		after, err := s.GetBranch(ctx, "a")
		if err != nil {
			t.Fatal(err)
		}
		if after.PublishedSHA != "sha-a" || after.PublishedRef != before.PublishedRef || after.HeadSHA != before.HeadSHA {
			t.Errorf("branch = %+v; want it as before the fixer: %+v", after, before)
		}
	})
}

func TestReopenRestoresTheExactPublishedStatusAndApprovalOfHeldDescendants(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		ctx := context.Background()
		s := newStore(t)
		holdsGoalTasks(t, s, []string{"a", "b"}, [][2]string{{"b", "a"}})
		storeSeedStatus(t, s, "g/a", TaskVerified)
		storeSeedStatus(t, s, "g/b", TaskVerified)
		approve(t, s, "g/b", 1)
		storeSeedStatus(t, s, "g/b", status)
		if _, err := s.RejectTask(ctx, Claimer{}, "g/a", "rejected"); err != nil {
			t.Fatal(err)
		}
		holdsWant(t, s, map[string]holdsState{"g/b": {TaskBlocked, "g/a", status}})
		assertApproved(t, s, "g/b", 1)
		if _, err := s.ReopenRejected(ctx, "g/a"); err != nil {
			t.Fatal(err)
		}
		holdsWant(t, s, map[string]holdsState{"g/a": {TaskPending, "", ""}, "g/b": {status, "", ""}})
		assertApproved(t, s, "g/b", 1)
	})
}

func TestPublishedDescendantOfTwoRejectedTasksKeepsItsApproval(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		ctx := context.Background()
		s := newStore(t)
		holdsGoalTasks(t, s, []string{"a", "b", "c"}, [][2]string{{"c", "a"}, {"c", "b"}})
		storeSeedStatus(t, s, "g/a", TaskVerified)
		storeSeedStatus(t, s, "g/b", TaskVerified)
		storeSeedStatus(t, s, "g/c", TaskVerified)
		approve(t, s, "g/c", 1)
		storeSeedStatus(t, s, "g/c", status)
		for _, id := range []string{"g/a", "g/b"} {
			if _, err := s.RejectTask(ctx, Claimer{}, id, "rejected"); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"g/b", "g/a"} {
			holdsWant(t, s, map[string]holdsState{"g/c": {TaskBlocked, id, status}})
			if _, err := s.ReopenRejected(ctx, id); err != nil {
				t.Fatal(err)
			}
		}
		holdsWant(t, s, map[string]holdsState{"g/c": {status, "", ""}})
		assertApproved(t, s, "g/c", 1)
	})
}

func TestRejectTaskClearsTheApprovalOfAPublishedTaskItself(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		s := newStore(t)
		fixerReturnApproved(t, s, "a", status, "sha")
		if _, err := s.RejectTask(context.Background(), Claimer{}, "a", "rejected"); err != nil {
			t.Fatal(err)
		}
		assertCleared(t, s, "a")
	})
}

func TestReviewTasksAndPublishedSummariesListEveryPublishedStatus(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	a := repoScopeOpen(t, path, repoScopeA, nil)
	b := repoScopeOpen(t, path, repoScopeB, nil)
	all := repoScopeOpen(t, path, Repo{}, nil)
	// The clock is fixed, so each listing orders by id.
	for id, status := range map[string]string{
		"t1": TaskCIRed, "t2": TaskVerified, "t3": TaskPublished, "t4": TaskCIGreen, "t5": TaskLanded, "t6": TaskBlocked, "t7": TaskPending, "t8": TaskMergeable,
	} {
		statsModelsTask(t, a, id, "S", "low", status, statsModelsAttempt{1, RoleImplementer, "sonnet", 1.5})
	}
	statsModelsTask(t, b, "u1", "S", "low", TaskCIGreen)

	for _, c := range []struct {
		name string
		s    *Store
		want []string
	}{
		{"repository A", a, []string{"t1 ci-red", "t3 published", "t4 ci-green", "t8 mergeable"}},
		{"repository B", b, []string{"u1 ci-green"}},
		{"unscoped", all, []string{"t1 ci-red", "t3 published", "t4 ci-green", "t8 mergeable", "u1 ci-green"}},
	} {
		sums, err := c.s.PublishedSummaries(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, ts := range sums {
			got = append(got, ts.ID+" "+ts.Status)
			if ts.ID != "u1" && (ts.Attempts != 1 || ts.Usage.CostUSD != 1.5) {
				t.Errorf("%s: %s = %+v; want 1 attempt costing 1.5", c.name, ts.ID, ts)
			}
		}
		if !slices.Equal(got, c.want) {
			t.Errorf("%s: PublishedSummaries = %v, want %v", c.name, got, c.want)
		}
	}

	review, err := a.ReviewTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, r := range review {
		got = append(got, r.ID+" "+r.Status)
	}
	if want := []string{"t1 ci-red", "t2 verified", "t3 published", "t4 ci-green", "t8 mergeable"}; !slices.Equal(got, want) {
		t.Errorf("ReviewTasks = %v, want %v", got, want)
	}
}

func TestStatsCountEveryPublishedStatusAsPassedAndFinished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	for i, status := range spsStatuses {
		statsModelsTask(t, s, status, "S", "low", status, statsModelsAttempt{1, RoleImplementer, "sonnet", float64(i + 1)})
	}
	stats, err := s.ModelStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(stats) != 1 || stats[0].Tasks != 4 || stats[0].FirstAttemptPass != 1 {
		t.Errorf("ModelStats = %+v; want one group of 4 tasks that all passed at the first attempt", stats)
	}
	costs, err := s.GroupTaskCosts(ctx, "S", "low", "sonnet")
	if err != nil {
		t.Fatal(err)
	}
	if want := []float64{1, 2, 3, 4}; !slices.Equal(costs, want) {
		t.Errorf("GroupTaskCosts = %v, want %v", costs, want)
	}
}

func TestDropRefusesEveryPublishedStatus(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		s := newStore(t)
		verifiedTask(t, s, "a")
		storeSeedStatus(t, s, "a", status)
		err := s.DropTask(context.Background(), "a", "drop")
		if err == nil || !strings.Contains(err.Error(), "it is "+status+"; request changes on it or merge it instead") {
			t.Fatalf("DropTask = %v; want the refusal for published tasks naming %s", err, status)
		}
		if st, _ := taskStatus(t, s, "a"); st != status {
			t.Errorf("a = %s after a refused drop, want %s", st, status)
		}
	})
}

func TestClaimCommandTakesTheGateOfEveryPublishedStatusFirst(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		s := claimStore(t, nil, "impl", "pub")
		cqSetStatus(t, s, "impl", TaskRunning)
		cqSetStatus(t, s, "pub", status)
		kwQueue(t, s, CommandGate, "impl", kwcAt)
		newer, _ := kwQueue(t, s, CommandGate, "pub", kwcAt.Add(time.Minute))
		if w, ok := cqClaimAs(t, s, kwcClaimer(101), ClaimAll()); !ok || w.ID != newer {
			t.Fatalf("claimed %+v, %v; want the %s task's gate %d", w, ok, status, newer)
		}
	})
}

func TestGoalUnblockCountsEveryPublishedStatusAsSettled(t *testing.T) {
	t.Parallel()
	spsEach(t, func(t *testing.T, status string) {
		s := newStore(t)
		unblockGoalSetup(t, s, []string{"a", "b"}, map[string]string{"g/a": TaskBlocked, "g/b": status})
		if err := s.SetTaskStatus(context.Background(), "g/a", TaskVerified, "", ""); err != nil {
			t.Fatal(err)
		}
		unblockGoalWant(t, s, GoalDone)
	})
}
