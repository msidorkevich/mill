package store

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/taskspec"
)

var (
	repoScopeA = Repo{Root: "/work/alpha", Remote: "git@example.com:org/alpha.git"}
	repoScopeB = Repo{Root: "/work/beta"}
)

// repoScopeStores are two stores scoped to repositories A and B and one unscoped store, all
// on the same database file.
type repoScopeStores struct {
	a, b, all *Store
	// goalA and goalB are the approved goals of A and B.
	goalA, goalB string
}

// repoScopeOpen opens path scoped to repo (unscoped when repo.Root is empty). Claims whose
// pid is in dead are judged dead, every other claim alive.
func repoScopeOpen(t *testing.T, path string, repo Repo, dead map[int]bool) *Store {
	t.Helper()
	s, err := Open(context.Background(), path, Options{
		Now:        func() time.Time { return fixed },
		Repo:       repo,
		ClaimAlive: func(c TaskClaim) (bool, error) { return !dead[c.PID], nil },
	})
	if err != nil {
		t.Fatalf("Open(%q): %v", repo.Root, err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// repoScopeSetup opens the three stores and gives each repository an approved goal and the
// single tasks <p>-pending, <p>-run and <p>-rev (p is "a" or "b").
func repoScopeSetup(t *testing.T, dead map[int]bool) repoScopeStores {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	st := repoScopeStores{
		a:   repoScopeOpen(t, path, repoScopeA, dead),
		b:   repoScopeOpen(t, path, repoScopeB, dead),
		all: repoScopeOpen(t, path, Repo{}, dead),
	}
	for _, r := range []struct {
		s    *Store
		p    string
		goal *string
	}{{st.a, "a", &st.goalA}, {st.b, "b", &st.goalB}} {
		g, err := r.s.CreateGoal(ctx, "goal "+r.p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.s.ApproveGoal(ctx, g.ID, goalPlan()); err != nil {
			t.Fatal(err)
		}
		*r.goal = g.ID
		for _, suffix := range []string{"-pending", "-run", "-rev"} {
			id := r.p + suffix
			if err := r.s.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "s", Size: "S"}); err != nil {
				t.Fatal(err)
			}
		}
		for _, status := range []string{TaskRunning, TaskVerified} {
			if err := r.s.SetTaskStatus(ctx, r.p+"-rev", status, "", ""); err != nil {
				t.Fatal(err)
			}
		}
	}
	return st
}

// repoScopeRunning makes task id running under a claim of pid, with one running attempt.
func repoScopeRunning(t *testing.T, s *Store, id string, pid int) {
	t.Helper()
	ctx := context.Background()
	if err := s.ClaimTasks(ctx, Claimer{Owner: id + "-owner", PID: pid, Command: "run"}, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, id, TaskRunning, PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, id, 1, RoleImplementer); err != nil {
		t.Fatal(err)
	}
}

// repoScopeClaimCount returns how many claims the database holds on task id.
func repoScopeClaimCount(t *testing.T, s *Store, id string) int {
	t.Helper()
	var n int
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM task_claims WHERE task_id = ?`, id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// repoScopeHasOther reports whether any id in ids belongs to the other repository: it starts
// with otherPrefix ("b-" or "a-") or is a task of otherGoal.
func repoScopeHasOther(ids []string, otherPrefix, otherGoal string) bool {
	for _, id := range ids {
		if strings.HasPrefix(id, otherPrefix) || strings.HasPrefix(id, otherGoal+"/") || id == otherGoal {
			return true
		}
	}
	return false
}

func repoScopeSorted(ids []string) []string {
	out := append([]string(nil), ids...)
	sort.Strings(out)
	return out
}

func TestRepoScopeScheduleCandidatesListsOnlyOwnRepository(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)

	for _, c := range []struct {
		name               string
		s                  *Store
		goal, other, oPref string
		single             []string
	}{
		{"A", st.a, st.goalA, st.goalB, "b-", []string{"a-pending", "a-run"}},
		{"B", st.b, st.goalB, st.goalA, "a-", []string{"b-pending", "b-run"}},
	} {
		sched, err := c.s.ScheduleCandidates(ctx)
		if err != nil {
			t.Fatalf("%s: ScheduleCandidates: %v", c.name, err)
		}
		var goals, tasks, single []string
		for _, g := range sched.Goals {
			goals = append(goals, g.ID)
		}
		for _, tk := range sched.Tasks {
			tasks = append(tasks, tk.ID)
			if tk.GoalID == "" {
				single = append(single, tk.ID)
			}
		}
		if !reflect.DeepEqual(goals, []string{c.goal}) {
			t.Errorf("%s: schedule goals = %v, want [%s]", c.name, goals, c.goal)
		}
		if repoScopeHasOther(tasks, c.oPref, c.other) {
			t.Errorf("%s: schedule tasks %v include the other repository's tasks", c.name, tasks)
		}
		if !reflect.DeepEqual(single, c.single) {
			t.Errorf("%s: pending single tasks = %v, want %v", c.name, single, c.single)
		}
		for id := range sched.Deps {
			if repoScopeHasOther([]string{id}, c.oPref, c.other) {
				t.Errorf("%s: schedule deps list %s of the other repository", c.name, id)
			}
		}
	}

	sched, err := st.all.ScheduleCandidates(ctx)
	if err != nil {
		t.Fatalf("unscoped ScheduleCandidates: %v", err)
	}
	var goals, single []string
	for _, g := range sched.Goals {
		goals = append(goals, g.ID)
	}
	for _, tk := range sched.Tasks {
		if tk.GoalID == "" {
			single = append(single, tk.ID)
		}
	}
	if want := []string{st.goalA, st.goalB}; !reflect.DeepEqual(goals, want) {
		t.Errorf("unscoped schedule goals = %v, want %v", goals, want)
	}
	if want := []string{"a-pending", "a-run", "b-pending", "b-run"}; !reflect.DeepEqual(repoScopeSorted(single), want) {
		t.Errorf("unscoped pending single tasks = %v, want %v", single, want)
	}
}

func TestRepoScopeRecoverInterruptedLeavesOtherRepositoryAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// Both claim holders are dead.
	st := repoScopeSetup(t, map[int]bool{100: true, 200: true})
	repoScopeRunning(t, st.a, "a-run", 100)
	repoScopeRunning(t, st.b, "b-run", 200)

	recoverable, err := st.a.RecoverableAttempts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(recoverable) != 1 || recoverable[0].TaskID != "a-run" {
		t.Errorf("A RecoverableAttempts = %+v, want only the attempt of a-run", recoverable)
	}

	tasks, attempts, err := st.a.RecoverInterrupted(ctx, nil)
	if err != nil || tasks != 1 || attempts != 1 {
		t.Fatalf("A RecoverInterrupted = %d, %d, %v; want 1, 1, nil", tasks, attempts, err)
	}
	for id, want := range map[string]string{"a-run": TaskPending, "b-run": TaskRunning} {
		got, err := st.all.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != want {
			t.Errorf("%s status = %s, want %s", id, got.Status, want)
		}
	}
	for id, want := range map[string]string{"a-run": AttemptAbandoned, "b-run": AttemptRunning} {
		atts, err := st.all.Attempts(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if len(atts) != 1 || atts[0].Status != want {
			t.Errorf("%s attempts = %+v, want one %s", id, atts, want)
		}
	}
	if n := repoScopeClaimCount(t, st.all, "a-run"); n != 0 {
		t.Errorf("a-run claims after A's recovery = %d, want 0 (its holder is dead)", n)
	}
	if n := repoScopeClaimCount(t, st.all, "b-run"); n != 1 {
		t.Errorf("b-run claims after A's recovery = %d, want 1 (B's claim is not A's to delete)", n)
	}
	evs, err := st.all.TaskEvents(ctx, "b-run")
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind == "task-recovered" {
			t.Errorf("b-run has a task-recovered event after A's recovery: %+v", e)
		}
	}

	tasks, attempts, err = st.b.RecoverInterrupted(ctx, nil)
	if err != nil || tasks != 1 || attempts != 1 {
		t.Fatalf("B RecoverInterrupted = %d, %d, %v; want 1, 1, nil", tasks, attempts, err)
	}
	got, err := st.all.GetTask(ctx, "b-run")
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != TaskPending {
		t.Errorf("b-run status after B's recovery = %s, want pending", got.Status)
	}
}

func TestRepoScopeListingsAreScopedAndUnscopedStoreSeesBoth(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil) // every claim holder is alive
	repoScopeRunning(t, st.a, "a-run", 100)
	repoScopeRunning(t, st.b, "b-run", 200)
	// A running stage (no running attempt) in each repository.
	for _, c := range []struct {
		s  *Store
		id string
	}{{st.a, "a-pending"}, {st.b, "b-pending"}} {
		if err := c.s.SetTaskStatus(ctx, c.id, TaskRunning, PhaseGate, ""); err != nil {
			t.Fatal(err)
		}
	}

	type lists struct{ review, attempts, stages, claims, summaries []string }
	read := func(s *Store) lists {
		t.Helper()
		var l lists
		rev, err := s.ReviewTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range rev {
			l.review = append(l.review, r.ID)
		}
		atts, err := s.RunningAttempts(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, a := range atts {
			l.attempts = append(l.attempts, a.TaskID)
		}
		stages, err := s.RunningStages(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range stages {
			l.stages = append(l.stages, r.TaskID)
		}
		claims, err := s.ClaimedTasks(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for id := range claims {
			l.claims = append(l.claims, id)
		}
		sums, err := s.TaskSummaries(ctx, TaskVerified)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range sums {
			l.summaries = append(l.summaries, r.ID)
		}
		for _, p := range []*[]string{&l.review, &l.attempts, &l.stages, &l.claims, &l.summaries} {
			*p = repoScopeSorted(*p)
		}
		return l
	}

	for _, c := range []struct {
		name string
		s    *Store
		want lists
	}{
		{"A", st.a, lists{[]string{"a-rev"}, []string{"a-run"}, []string{"a-pending"}, []string{"a-run"}, []string{"a-rev"}}},
		{"B", st.b, lists{[]string{"b-rev"}, []string{"b-run"}, []string{"b-pending"}, []string{"b-run"}, []string{"b-rev"}}},
		{"unscoped", st.all, lists{
			[]string{"a-rev", "b-rev"}, []string{"a-run", "b-run"}, []string{"a-pending", "b-pending"},
			[]string{"a-run", "b-run"}, []string{"a-rev", "b-rev"},
		}},
	} {
		if got := read(c.s); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s listings = %+v, want %+v", c.name, got, c.want)
		}
	}
}

func TestRepoScopeStoreRefusesChangesToOtherRepositoryTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	if err := st.b.SetTaskStatus(ctx, "b-run", TaskRunning, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := st.b.SetTaskStatus(ctx, "b-run", TaskBlocked, "", "stuck"); err != nil {
		t.Fatal(err)
	}

	var other *OtherRepoError
	if err := st.a.DropTask(ctx, "b-run", "not mine"); !errors.As(err, &other) {
		t.Errorf("A DropTask(b-run) = %v, want *OtherRepoError", err)
	}
	if err := st.a.SetTaskStatus(ctx, "b-pending", TaskBlocked, "", "x"); !errors.As(err, &other) {
		t.Errorf("A SetTaskStatus(b-pending) = %v, want *OtherRepoError", err)
	}
	if err := st.a.ClaimTasks(ctx, Claimer{Owner: "o", PID: 1, Command: "run"}, []string{"b-pending"}); !errors.As(err, &other) {
		t.Errorf("A ClaimTasks(b-pending) = %v, want *OtherRepoError", err)
	}
	for id, want := range map[string]string{"b-run": TaskBlocked, "b-pending": TaskPending} {
		got, err := st.all.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != want {
			t.Errorf("%s status = %s, want %s (unchanged)", id, got.Status, want)
		}
	}
	if n := repoScopeClaimCount(t, st.all, "b-pending"); n != 0 {
		t.Errorf("b-pending claims = %d, want 0", n)
	}
	if err := st.all.DropTask(ctx, "b-run", "operator"); err != nil {
		t.Errorf("unscoped DropTask(b-run) = %v, want nil", err)
	}
}

func TestRepoScopeGateSlotsShareOnePoolAcrossRepositories(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)

	releaseA, err := st.a.AcquireGateSlot(ctx, GateHolder{TaskID: "a-run", Attempt: 1, PID: 100}, 1, time.Millisecond, nil)
	if err != nil {
		t.Fatalf("A AcquireGateSlot: %v", err)
	}
	// B must wait for A's slot: the only slot of the shared pool is held.
	waitCtx, cancel := context.WithCancel(ctx)
	waited := false
	_, err = st.b.AcquireGateSlot(waitCtx, GateHolder{TaskID: "b-run", Attempt: 1, PID: 200}, 1, time.Millisecond,
		func() { waited = true; cancel() })
	cancel()
	if !waited || err == nil {
		t.Fatalf("B AcquireGateSlot while A holds the only slot: waited = %v, err = %v; want a wait and an error", waited, err)
	}
	if err := releaseA(); err != nil {
		t.Fatalf("release A's slot: %v", err)
	}
	releaseB, err := st.b.AcquireGateSlot(ctx, GateHolder{TaskID: "b-run", Attempt: 1, PID: 200}, 1, time.Millisecond,
		func() { t.Error("B waited for a slot after A released the only one") })
	if err != nil {
		t.Fatalf("B AcquireGateSlot after A's release: %v", err)
	}
	var n int
	if err := st.all.DB().QueryRow(`SELECT COUNT(*) FROM gate_slots`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Errorf("gate slots held = %d, want 1", n)
	}
	if err := releaseB(); err != nil {
		t.Fatalf("release B's slot: %v", err)
	}
}
