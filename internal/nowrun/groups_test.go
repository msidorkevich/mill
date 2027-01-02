package nowrun

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/waits"
)

// maxGates is the gate limit the group tests read queued waits with.
const maxGates = 2

// maxAgents is the agent limit the group tests read queued waits with.
const maxAgents = 2

// grpOptions are Options that read why the queued commands of s wait from s.
func grpOptions(s *store.Store) Options {
	return Options{QueuedWaits: func(ctx context.Context) (map[int64]string, error) {
		return s.QueuedCommandWaits(ctx, maxAgents, maxGates)
	}}
}

// grpFillGates takes every gate slot.
func grpFillGates(t *testing.T, s *store.Store) {
	t.Helper()
	for range maxGates {
		release, ok, err := s.TryGateSlot(context.Background(), store.GateHolder{PID: 1}, maxGates)
		if err != nil || !ok {
			t.Fatalf("take a gate slot: %v, %v", ok, err)
		}
		t.Cleanup(func() {
			if err := release(); err != nil {
				t.Errorf("release a gate slot: %v", err)
			}
		})
	}
}

// grpQueue queues a gate of task at at with priority.
func grpQueue(t *testing.T, s *store.Store, task string, priority int, at time.Time) {
	t.Helper()
	spec := store.QueueSpec{Kind: store.CommandGate, TaskID: task, Priority: priority}
	if _, queued, err := s.QueueCommand(context.Background(), spec, at); err != nil || !queued {
		t.Fatalf("queue the gate of %s: %v, %v", task, queued, err)
	}
}

func grpWant(t *testing.T, got []Row, want ...string) {
	t.Helper()
	if ls := lines(got); !slices.Equal(ls, want) {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(ls, "\n"), strings.Join(want, "\n"))
	}
}

func TestRowsGroupByStateWhateverTheTaskIDs(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "g207/a", "g208/a", "g208/b", "g209/a")
	grpQueue(t, s, "g209/a", 0, t0)
	grrRunning(t, s, t0)
	grpQueue(t, s, "g208/b", 0, t0.Add(time.Minute))
	grpQueue(t, s, "g208/a", 0, t0.Add(2*time.Minute))
	setWait(t, s, "g207/a", store.Wait{Kind: store.WaitTask, Tasks: []string{"g209/a"}, Detail: "x.go"})
	storetest.SetStatus(t, s, "g209/a", store.TaskRunning)
	grpFillGates(t, s)

	grpWant(t, grouped(t, s, grpOptions(s)),
		"Running (1)",
		"gate g209/a  running 3m04s  holder h",
		"Queued for a slot (2): gates 2 of 2 in use",
		"1. gate g208/b  queued 2m04s",
		"2. gate g208/a  queued 1m04s",
		"Blocked, clears by itself (1)",
		"g207/a  until g209/a stops running (shares x.go)",
	)
}

func TestRowsGroupNumbersQueuedCommandsInTheOrderTheyStart(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a", "b", "c", "d")
	for i, id := range []string{"a", "b", "c", "d"} {
		priority := 0
		if id == "d" {
			priority = 1
		}
		grpQueue(t, s, id, priority, t0.Add(time.Duration(i)*time.Second))
	}
	storetest.SetStatus(t, s, "c", store.TaskVerified)
	grpFillGates(t, s)

	var listed []string
	for _, r := range grouped(t, s, grpOptions(s)) {
		if r.Position > 0 {
			listed = append(listed, r.TaskID)
		}
	}
	// The queue itself says which order is right.
	var started []string
	for range 4 {
		started = append(started, grrRunning(t, s, now).TaskID)
	}
	if want := []string{"c", "d", "a", "b"}; !slices.Equal(started, want) || !slices.Equal(listed, want) {
		t.Errorf("listed %q, started %q, want both %q", listed, started, want)
	}
}

func TestRowsGroupRunningIsOldestFirstWithStepsAfterTheirCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b", "c")
	claim(t, s, "sync", 4242, "b") // since t0
	grpQueue(t, s, "a", 0, t0)
	grrRunning(t, s, t0.Add(time.Minute))
	grpQueue(t, s, "c", 0, t0)
	c := grrRunning(t, s, t0.Add(-time.Minute))
	if err := s.SetCommandStep(ctx, c.ID, "h", "re-run of 2 failed tests", t0.Add(2*time.Minute)); err != nil {
		t.Fatal(err)
	}
	grpWant(t, grouped(t, s, grpOptions(s)),
		"Running (3)",
		"gate c  running 4m04s  holder h",
		"re-run of 2 failed tests c  running 1m04s  holder h",
		"b  claimed by sync (pid 4242): -  held 3m04s",
		"gate a  running 2m04s  holder h",
	)
}

func TestRowsGroupQueuedForAnotherReasonIsNotQueuedForASlot(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	grpQueue(t, s, "a", 0, t0)
	grpWant(t, grouped(t, s, grpOptions(s)),
		"Blocked, clears by itself (1)",
		"gate a  queued 3m04s  waits: waiting for the executor to take it",
	)
}

func TestRowsGroupAgentsOfFullSlotClassesAreQueuedForASlot(t *testing.T) {
	t.Parallel()
	rows := []Row{
		{Kind: KindCommand, TaskID: "a", State: store.CommandQueued, Waits: store.AgentsFullWait(2, 2)},
		{Kind: KindCommand, TaskID: "b", State: store.CommandQueued, Waits: store.InFlightFullWait(3, 3)},
	}
	got := Filter(rows, func(Row) bool { return true })
	want := "Queued for a slot (2): agents 2 of 2 in use, max_in_flight 3 of 3 in use"
	if len(got) != 3 || got[0].Kind != KindHeader || got[0].What != want {
		t.Errorf("rows = %+v, want both under the header %q", got, want)
	}
}

func TestRowsGroupHidesTheHolderOfThePrintingProcessOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b")
	other := "1-0011-2233"
	for _, h := range []struct {
		task  string
		owner store.Claimer
	}{
		{"a", store.NewClaimer("run")},
		{"b", store.Claimer{Owner: other, PID: 1, Command: "run", Executable: "mill"}},
	} {
		grpQueue(t, s, h.task, 0, t0)
		if _, ok, err := s.ClaimCommand(ctx, h.owner, t0); err != nil || !ok {
			t.Fatalf("claim the gate of %s: %v, %v", h.task, ok, err)
		}
	}
	grpWant(t, grouped(t, s, grpOptions(s)),
		"Running (2)",
		"gate a  running 3m04s",
		"gate b  running 3m04s  holder "+other,
	)
}

func TestRowsGroupOfWaitFollowsKindAndDeadness(t *testing.T) {
	t.Parallel()
	for _, kind := range []string{store.WaitParent, store.WaitTask, store.WaitCombined, store.WaitBaseRed, store.WaitHold, store.WaitPass} {
		r := Row{Kind: KindWait, TaskID: "a", Waits: "the same text", Wait: store.Wait{Kind: kind}}
		if g := groupOf(r); g != groupClears {
			t.Errorf("a live %s wait is in %q, want %q", kind, groupTitles[g], groupTitles[groupClears])
		}
		r.Dead = true
		if g := groupOf(r); g != groupNeedsYou {
			t.Errorf("a dead %s wait is in %q, want %q", kind, groupTitles[g], groupTitles[groupNeedsYou])
		}
	}
	for _, kind := range []string{store.WaitOperator, store.WaitBudget, store.WaitBlock, "from-a-newer-mill"} {
		r := Row{Kind: KindWait, TaskID: "a", Waits: "the same text", Wait: store.Wait{Kind: kind}}
		if g := groupOf(r); g != groupNeedsYou {
			t.Errorf("a %s wait is in %q, want %q", kind, groupTitles[g], groupTitles[groupNeedsYou])
		}
	}
}

func TestRowsGroupWaitsEachNamesItsEnd(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "x", "a", "b", "c", "d", "e", "f")
	gated(t, s, "x", store.TaskPublished, "")
	gated(t, s, "c", store.TaskPublished, "")
	for id, w := range map[string]store.Wait{
		"a": {Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"x"}},
		"b": {Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"x", "a"}},
		"c": {Kind: store.WaitCombined, Tasks: []string{"x"}, Head: "h-c", Base: "b1", Detail: "a.go"},
		"d": {Kind: store.WaitHold, Ref: store.WaitHoldHost},
		"e": {Kind: store.WaitPass},
		"f": agentSlot,
	} {
		setWait(t, s, id, w)
	}
	grpWant(t, grouped(t, s, grpOptions(s)),
		"Blocked, clears by itself (6)",
		"a  until x lands",
		"b  until x, a are published",
		"c  until a combined check with x passes (both change a.go)",
		"d  until the host works again",
		"e  until mill's next pass",
		"f  until an agent slot is free (max_parallel = 2)",
	)
	red := Row{Kind: KindWait, TaskID: "a", Wait: store.Wait{Kind: store.WaitBaseRed, Ref: "master", Head: "abcdef0123", Detail: "TestX"}}
	if got, want := Line(red, now), "a  until the base branch master is green (at abcdef0 it fails TestX)"; got != want {
		t.Errorf("line = %q, want %q", got, want)
	}
}

func TestRowsGroupNeedsYouSaysWhatToDo(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "g1/a", "g1/b", "g1/c", "g1/d", "g1/e", "g1/f")
	for id, c := range map[string]store.BlockClear{
		"g1/b": {Kind: store.ClearBudget, Ref: "g1/b"},
		"g1/c": {Kind: store.ClearBudget, Ref: "g1"},
		"g1/d": {Kind: store.ClearOperator},
		"g1/e": {Kind: store.ClearTaskLands, Ref: "g2/x"},
	} {
		if err := s.BlockWithClear(ctx, id, "rejected twice", c); err != nil {
			t.Fatal(err)
		}
	}
	gated(t, s, "g1/a", store.TaskPublished, "abcdef0123")
	setWait(t, s, "g1/a", store.Wait{Kind: store.WaitCommand, For: store.CommandGate, Head: "abcdef0123"}) // dead
	setWait(t, s, "g1/f", store.Wait{Kind: store.WaitOperator, For: store.WaitForRemote})
	grpWant(t, grouped(t, s, grpOptions(s)),
		"Needs you (6)",
		"g1/a  waits for a re-gate, but no gate is queued",
		"g1/b  grant budget: mill task grant g1/b",
		"g1/c  raise [budget.goal] of g1 in .mill/config.toml, then run: mill task retry g1/c",
		"g1/d  blocked: rejected twice; resolve it, then run: mill task retry g1/d",
		"g1/e  blocked, clears when g2/x lands; to go on before that: mill task retry g1/e",
		"g1/f  configure a git remote, then run: mill sync",
	)
}

func TestRowsGroupBlockedTaskThatIsWorkedOnAsksForNoRetryYet(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	addTasks(t, s, "a")
	if err := s.BlockWithClear(context.Background(), "a", "rejected twice", store.BlockClear{Kind: store.ClearOperator}); err != nil {
		t.Fatal(err)
	}
	claim(t, s, "task rebase", 4242, "a")
	grpWant(t, grouped(t, s, grpOptions(s)),
		"Running (1)",
		"a  claimed by task rebase (pid 4242): -  held 3m04s",
		"Needs you (1)",
		"a  blocked, the operator: rejected twice; something runs on it now: act when that ends",
	)
}

func TestRowsGroupFilterCountsOnlyTheRowsItKeeps(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "g1/a", "g1/b", "g2/a", "g2/b", "g2/c")
	grpQueue(t, s, "g1/a", 0, t0)
	grrRunning(t, s, t0)
	grpQueue(t, s, "g2/a", 0, t0)
	c := grrRunning(t, s, t0)
	if err := s.SetCommandStep(ctx, c.ID, "h", "re-run of 2 failed tests", t0); err != nil {
		t.Fatal(err)
	}
	grpQueue(t, s, "g1/b", 0, t0)
	grpQueue(t, s, "g2/b", 0, t0.Add(time.Minute))
	setWait(t, s, "g2/c", agentSlot)
	grpFillGates(t, s)
	all := grouped(t, s, grpOptions(s))

	grpWant(t, Filter(all, func(r Row) bool { return strings.HasPrefix(r.TaskID, "g2/") && r.Kind != KindWait }),
		"Running (1)",
		"gate g2/a  running 3m04s  holder h",
		"re-run of 2 failed tests g2/a  running 3m04s  holder h",
		"Queued for a slot (1): gates 2 of 2 in use",
		"2. gate g2/b  queued 2m04s",
	)
	if got := Filter(all, func(Row) bool { return false }); len(got) != 0 {
		t.Errorf("rows = %+v, want none, not even a header", got)
	}
}

func TestRowsGroupIsEmptyWithoutRows(t *testing.T) {
	t.Parallel()
	s := openStore(t)
	if got := grouped(t, s, Options{QueuedWaits: noWaits, Waits: waits.Options{}}); len(got) != 0 {
		t.Errorf("rows = %+v, want none, not even a header", got)
	}
}

func TestRowsGroupLinesDoNotDoubleWaiting(t *testing.T) {
	t.Parallel()
	w := store.Wait{Kind: store.WaitTask, Tasks: []string{"b"}, Detail: "x.go"} // its Text starts with "waiting: "
	for _, r := range []Row{
		{Kind: KindWait, TaskID: "a", Waits: w.Text(), Wait: w},
		{Kind: KindWait, TaskID: "a", Waits: w.Text()},
	} {
		if l := Line(r, now); strings.Contains(l, "waiting: waiting:") || !strings.Contains(l, "x.go") {
			t.Errorf("line = %q, want the shared path and no doubled waiting:", l)
		}
	}
}
