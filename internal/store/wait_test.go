package store

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
)

var swtWait = Wait{Kind: WaitTask, Tasks: []string{"g1/b"}, Detail: "internal/<x>/**"}

func swrTask(t *testing.T, s *Store, id string) Task {
	t.Helper()
	task, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

func swrEvents(t *testing.T, s *Store) (n int) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT COUNT(*) FROM events`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// swtSetOld writes reason to the wait_reason column of id, as an older mill did.
func swtSetOld(t *testing.T, s *Store, id, reason string) {
	t.Helper()
	if _, err := s.DB().Exec(`UPDATE tasks SET wait_reason = ? WHERE id = ?`, reason, id); err != nil {
		t.Fatal(err)
	}
}

// swtOld reads the wait_reason column of id, which an older mill shows.
func swtOld(t *testing.T, s *Store, id string) (reason string) {
	t.Helper()
	if err := s.DB().QueryRow(`SELECT wait_reason FROM tasks WHERE id = ?`, id).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	return reason
}

func swtSet(t *testing.T, s *Store, id string, w Wait) {
	t.Helper()
	if err := s.SetWait(context.Background(), id, w); err != nil {
		t.Fatalf("SetWait(%s, %+v): %v", id, w, err)
	}
}

func swtToken(t *testing.T, s *Store) int64 {
	t.Helper()
	tok, err := s.ChangeToken(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return int64(tok)
}

// swtCheck fails unless want (nil for none), and its text, is the wait got and reason hold.
func swtCheck(t *testing.T, what string, got *Wait, reason string, want *Wait) {
	t.Helper()
	text := ""
	if want != nil {
		text = want.Text()
	}
	if !reflect.DeepEqual(got, want) || reason != text {
		t.Errorf("%s: wait = %+v, reason %q; want %+v, %q", what, got, reason, want, text)
	}
}

func swtCheckTask(t *testing.T, s *Store, id string, want *Wait) {
	t.Helper()
	got := swrTask(t, s, id)
	swtCheck(t, "GetTask "+id, got.Wait, got.WaitReason, want)
}

// swtCheckSummary checks the wait of id in the lists of TaskSummaries and, for a published
// task, PublishedSummaries.
func swtCheckSummary(t *testing.T, s *Store, id, status string, want *Wait) {
	t.Helper()
	ctx := context.Background()
	lists := map[string]func() ([]TaskSummary, error){
		"TaskSummaries": func() ([]TaskSummary, error) { return s.TaskSummaries(ctx, "") },
	}
	if IsPublished(status) {
		lists["PublishedSummaries"] = func() ([]TaskSummary, error) { return s.PublishedSummaries(ctx) }
	}
	for name, list := range lists {
		sums, err := list()
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, sum := range sums {
			if sum.ID == id {
				found = true
				swtCheck(t, name, sum.Wait, sum.WaitReason, want)
			}
		}
		if !found {
			t.Errorf("%s lists no %s", name, id)
		}
	}
}

func TestWaitIsStoredAndReturnedWithItsText(t *testing.T) {
	t.Parallel()
	for _, status := range []string{TaskPending, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := repoScopeSetup(t, nil).a
			if status != TaskPending {
				storeSeedStatus(t, s, "a-pending", status)
			}
			events, before := swrEvents(t, s), swrTask(t, s, "a-pending")

			swtSet(t, s, "a-pending", swtWait)
			swtCheckTask(t, s, "a-pending", &swtWait)
			swtCheckSummary(t, s, "a-pending", status, &swtWait)
			if got := swrTask(t, s, "a-pending"); got.Status != status || !got.UpdatedAt.Equal(before.UpdatedAt) {
				t.Errorf("task = %s updated %v, want %s and %v left alone", got.Status, got.UpdatedAt, status, before.UpdatedAt)
			}

			tok := swtToken(t, s)
			swtSet(t, s, "a-pending", swtWait)
			if after := swtToken(t, s); after != tok {
				t.Errorf("setting the same wait again wrote to the store (%d, was %d)", after, tok)
			}

			other := swtWait
			other.Detail = "docs/**"
			swtSet(t, s, "a-pending", other)
			swtCheckTask(t, s, "a-pending", &other)

			swtSet(t, s, "a-pending", Wait{})
			swtCheckTask(t, s, "a-pending", nil)
			swtCheckSummary(t, s, "a-pending", status, nil)
			if n := swrEvents(t, s); n != events {
				t.Errorf("%d events, want %d: a wait records none", n, events)
			}
		})
	}
}

func TestWaitIsReturnedByGoalTasks(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	reserveGoal(t, s, 1)
	swtSet(t, s, "g1/t0", swtWait)
	tasks, err := s.GoalTasks(context.Background(), "g1")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 1 {
		t.Fatalf("goal tasks = %+v, want one", tasks)
	}
	swtCheck(t, "GoalTasks", tasks[0].Wait, tasks[0].WaitReason, &swtWait)
}

func TestWaitLeavesOtherStatusesUnchanged(t *testing.T) {
	t.Parallel()
	for _, status := range []string{TaskRunning, TaskVerified, TaskBlocked, TaskFailed, TaskLanded, TaskDropped} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := repoScopeSetup(t, nil).a
			storeSeedStatus(t, s, "a-pending", status)
			before, tok := swrTask(t, s, "a-pending"), swtToken(t, s)
			swtSet(t, s, "a-pending", swtWait)
			if got := swrTask(t, s, "a-pending"); !reflect.DeepEqual(got, before) {
				t.Errorf("task = %+v, want %+v unchanged", got, before)
			}
			if after := swtToken(t, s); after != tok {
				t.Errorf("the store was written (%d, was %d)", after, tok)
			}
		})
	}
}

func TestWaitRefusesUnknownTaskOtherRepositoryAndUnknownKind(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	if err := st.a.SetWait(ctx, "none", swtWait); !errors.Is(err, ErrNotFound) {
		t.Errorf("unknown task: %v, want ErrNotFound", err)
	}
	var other *OtherRepoError
	if err := st.a.SetWait(ctx, "b-pending", swtWait); !errors.As(err, &other) {
		t.Errorf("task of another repository: %v, want *OtherRepoError", err)
	}
	swtCheckTask(t, st.b, "b-pending", nil)
	for _, w := range []Wait{{Kind: "nonsense"}, {Detail: "no kind"}} {
		if err := st.a.SetWait(ctx, "a-pending", w); err == nil || !strings.Contains(err.Error(), "unknown kind") {
			t.Errorf("SetWait(%+v) = %v, want an unknown kind error", w, err)
		}
	}
	swtCheckTask(t, st.a, "a-pending", nil)
}

func TestWaitClearedByEveryStatusChange(t *testing.T) {
	t.Parallel()
	for _, from := range []string{TaskPending, TaskPublished, TaskCIGreen, TaskCIRed, TaskMergeable} {
		for _, to := range append([]string{from}, NextTaskStatuses(from)...) {
			t.Run(from+"-"+to, func(t *testing.T) {
				t.Parallel()
				s := repoScopeSetup(t, nil).a
				if from != TaskPending {
					storeSeedStatus(t, s, "a-pending", from)
				}
				swtSet(t, s, "a-pending", swtWait)
				if err := s.SetTaskStatus(context.Background(), "a-pending", to, "", ""); err != nil {
					t.Fatal(err)
				}
				if got := swrTask(t, s, "a-pending"); got.Status != to {
					t.Errorf("status = %s, want %s", got.Status, to)
				}
				swtCheckTask(t, s, "a-pending", nil)
			})
		}
	}
}

func TestWaitClearedByRecoveryOfItsRepository(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	swtSet(t, st.a, "a-pending", swtWait)
	swtSet(t, st.b, "b-pending", swtWait)
	if _, _, err := st.a.RecoverInterrupted(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	swtCheckTask(t, st.a, "a-pending", nil)
	swtCheckTask(t, st.b, "b-pending", &swtWait)
}

func TestWaitReasonJSONFieldIsTheTextOfTheWait(t *testing.T) {
	t.Parallel()
	s := repoScopeSetup(t, nil).a
	swtSetOld(t, s, "a-pending", "waiting: x")
	for _, w := range []Wait{{}, swtWait} {
		swtSet(t, s, "a-pending", w)
		b, err := json.Marshal(swrTask(t, s, "a-pending"))
		if err != nil {
			t.Fatal(err)
		}
		var got struct {
			WaitReason string `json:"wait_reason"`
		}
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.WaitReason != w.Text() {
			t.Errorf("wait_reason with wait %+v = %q, want %q", w, got.WaitReason, w.Text())
		}
	}
}

func TestWaitOfAnOlderMillIsNotShown(t *testing.T) {
	t.Parallel()
	for _, status := range []string{TaskPending, TaskPublished} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			s := repoScopeSetup(t, nil).a
			if status != TaskPending {
				storeSeedStatus(t, s, "a-pending", status)
			}
			swtSetOld(t, s, "a-pending", "waiting: x")
			swtCheckTask(t, s, "a-pending", nil)
			swtCheckSummary(t, s, "a-pending", status, nil)
			// Neither setting nor clearing a wait writes the old column.
			for _, w := range []Wait{swtWait, {}} {
				swtSet(t, s, "a-pending", w)
				if got := swtOld(t, s, "a-pending"); got != "waiting: x" {
					t.Errorf("old column after SetWait(%+v) = %q, want it left alone", w, got)
				}
			}
		})
	}
}

func TestWaitOfAnOlderMillIsClearedByStatusWriteAndRecovery(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	swtSetOld(t, st.a, "a-pending", "waiting: x")
	swtSetOld(t, st.b, "b-pending", "waiting: y")
	if _, _, err := st.a.RecoverInterrupted(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if got := swtOld(t, st.a, "a-pending"); got != "" {
		t.Errorf("old column after recovery = %q, want it cleared", got)
	}
	if got := swtOld(t, st.b, "b-pending"); got != "waiting: y" {
		t.Errorf("old column of another repository's task = %q, want it kept", got)
	}
	if err := st.b.SetTaskStatus(ctx, "b-pending", TaskRunning, PhaseImplement, ""); err != nil {
		t.Fatal(err)
	}
	if got := swtOld(t, st.b, "b-pending"); got != "" {
		t.Errorf("old column after a status write = %q, want it cleared", got)
	}
}

func TestWaitThatCannotBeDecodedIsAnErrorNamingTheTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, raw := range []string{`{"kind":`, `{}`} {
		s := repoScopeSetup(t, nil).a
		if _, err := s.DB().Exec(`UPDATE tasks SET wait = ? WHERE id = 'a-pending'`, raw); err != nil {
			t.Fatal(err)
		}
		_, getErr := s.GetTask(ctx, "a-pending")
		_, listErr := s.TaskSummaries(ctx, "")
		for name, err := range map[string]error{"GetTask": getErr, "TaskSummaries": listErr} {
			if err == nil || !strings.Contains(err.Error(), "task a-pending: corrupt wait") {
				t.Errorf("%s with wait %q: %v, want an error naming the task", name, raw, err)
			}
		}
	}
}

func TestWaitMigrationIsAdditiveAndKeepsTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := t.TempDir() + "/mill.db"
	const before = 56 // the schema version without tasks.wait
	if !migrations[before].Additive {
		t.Errorf("migration %d is not additive", before+1)
	}
	old, err := openWith(ctx, path, migrations[:before])
	if err != nil {
		t.Fatal(err)
	}
	reserveGoal(t, old, 1)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	swtCheckTask(t, s, "g1/t0", nil)
	swtSet(t, s, "g1/t0", swtWait)
	swtCheckTask(t, s, "g1/t0", &swtWait)
}

func TestWaitReasonMigrationIsAdditiveAndKeepsTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := t.TempDir() + "/mill.db"
	const before = 40 // the schema version without wait_reason
	if !migrations[before].Additive {
		t.Errorf("migration %d is not additive", before+1)
	}
	old, err := openWith(ctx, path, migrations[:before])
	if err != nil {
		t.Fatal(err)
	}
	reserveGoal(t, old, 1)
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	s := open(t, path)
	swtCheckTask(t, s, "g1/t0", nil)
	if got := swtOld(t, s, "g1/t0"); got != "" {
		t.Errorf("old column after migrating = %q, want none", got)
	}
}

func TestWaitTextIsTheShownSentence(t *testing.T) {
	t.Parallel()
	const head = "0123456789abcdef"
	parent := func(what string, tasks ...string) Wait {
		return Wait{Kind: WaitParent, For: what, Tasks: tasks}
	}
	block := func(kind, ref string) Wait { return Wait{Kind: WaitBlock, For: kind, Ref: ref} }
	for _, tc := range []struct {
		w    Wait
		want string
	}{
		{Wait{}, ""},
		// The scheduler.
		{Wait{Kind: WaitTask, Tasks: []string{"g1/b"}, Detail: "internal/x/**"}, "waiting: shares internal/x/** with g1/b (running)"},
		{Wait{Kind: WaitTask, Tasks: []string{"g1/b"}, For: WaitForCIFix}, "waiting: CI fix of g1/b takes the next agent slot"},
		{Wait{Kind: WaitSlot, Ref: WaitSlotInFlight, Limit: 6}, "waiting: max_in_flight = 6 tasks started"},
		{Wait{Kind: WaitSlot, Ref: WaitSlotInFlight, Limit: 1, Detail: WaitDetailBattery}, "waiting: on battery, one agent at a time"},
		{Wait{Kind: WaitSlot, Ref: WaitSlotInFlight, Limit: 2, Detail: WaitDetailBattery}, "waiting: on battery, 2 agents at a time"},
		{Wait{Kind: WaitSlot, Ref: WaitSlotAgents, Limit: 3}, "waiting for a free agent slot (max_parallel = 3)"},
		{parent(WaitForRedo, "g1/a"), "waiting for g1/a to be published again"},
		{Wait{Kind: WaitHold, Ref: WaitHoldHost}, "waiting for the host to work"},
		{Wait{Kind: WaitHold, Ref: WaitHoldReachable}, "waiting for the API and origin to be reachable"},
		{Wait{Kind: WaitBaseRed, Ref: "main", Head: head, Detail: "./a TestA, ./b TestB and 2 more"},
			"base branch red: main at 0123456 fails ./a TestA, ./b TestB and 2 more; starts when it is green"},
		{Wait{Kind: WaitBaseRed, Ref: "main", Head: "abc"}, "base branch red: main at abc fails its checks; starts when it is green"},
		// The keeper.
		{Wait{Kind: WaitCombined, Tasks: []string{"g2/a", "g3/b"}, Head: head, Base: "ba5e", Detail: "go.mod"},
			"waits for a combined check with g2/a, g3/b (both change go.mod)"},
		{Wait{Kind: WaitCommand, For: CommandGate, Head: head}, "its head 01234567 is re-gated; it is re-published when the gate ends"},
		{Wait{Kind: WaitPRMerge, Tasks: []string{"g1/a"}}, "waits for g1/a to land"},
		{Wait{Kind: WaitCIRun, Head: head}, "CI running at 01234567"},
		// The approval queue.
		{parent(WaitForLand, "g1/a"), "publishes when g1/a lands; run `mill sync` after merging it"},
		{parent(WaitForLand, "g1/a", "g1/b"), "publishes when g1/a, g1/b land; run `mill sync` after merging them"},
		{parent(WaitForLand), "publishes when its other dependencies land; run `mill sync` after merging them"},
		{Wait{Kind: WaitParent, For: WaitForLand, Tasks: []string{"g1/a"}, Detail: WaitDetailNoNetChange}, "lands when g1/a lands: it has no net change"},
		{parent(WaitForPublish, "g1/a"), "publishes when g1/a is published"},
		{parent(WaitForPublishChanges, "g1/a"), "publishes when g1/a publishes its new changes"},
		{parent(WaitForRestack, "g1/a"), "publishes after `mill sync` or `mill keep` restacks it onto g1/a"},
		{Wait{Kind: WaitParent, For: WaitForRestack, Tasks: []string{"g1/a"}, Ref: "g1/a"},
			"publishes after g1/a is restacked onto the base branch and published again (`mill sync` or `mill keep` restack it): g1/a lacks a landed dependency"},
		{Wait{Kind: WaitParent, For: WaitForRestack, Tasks: []string{"g1/a"}, Base: "main"}, "publishes when `mill sync` moves it onto main"},
		{parent("", "g1/a"), "publishes when g1/a is published or lands"},
		{parent(""), "publishes when its dependencies are published or landed"},
		{Wait{Kind: WaitSlot, Ref: WaitSlotAgents, For: WaitForResolve}, "conflicts with the base branch and waits for a free agent slot (max_parallel) to resolve it"},
		{Wait{Kind: WaitOperator, For: WaitForRemote}, "publishes when a remote is configured; run `mill sync` then"},
		{Wait{Kind: WaitCommand, For: CommandGate, Head: head, Detail: WaitDetailRestacked}, "publishes after its restacked branch is re-checked"},
		{Wait{Kind: WaitPass}, "publishes when a keeper pass or `mill sync` next reaches it"},
		// The running-now rows.
		{Wait{Kind: WaitBudget, Ref: "g1/a"}, "its budget"},
		{Wait{Kind: WaitSlot, Ref: WaitSlotGates}, "a gate slot"},
		{Wait{Kind: WaitOperator, Detail: "the gate failed"}, "the operator: the gate failed"},
		{block(ClearTaskLands, "g1/a"), "clears when g1/a lands"},
		{block(ClearGoalLands, "g1"), "clears when g1 lands"},
		{block(ClearReachable, ""), "clears when the API and origin are reachable"},
		{block(ClearBaseMoved, ""), "clears when the base branch moves"},
		{block(ClearBaseMoved, head), "clears when the base branch moves past " + head},
		{block(ClearCIGreen, head), "clears when CI at 01234567 passes"},
		{block(ClearHostWorks, ""), "clears when the host works again"},
		{block(ClearSlept, ""), "clears once the machine is awake"},
		{block(ClearOperator, ""), "waits for the operator"},
	} {
		if got := tc.w.Text(); got != tc.want {
			t.Errorf("Text of %+v\n got %q\nwant %q", tc.w, got, tc.want)
		}
	}
}

func TestWaitKeyIsItsKindAndReferences(t *testing.T) {
	t.Parallel()
	w := Wait{Kind: WaitCombined, Ref: "r", Tasks: []string{"g1/a", "g1/b"}, Head: "h", Base: "b", For: "f", Detail: "d", Limit: 1}
	with := func(f func(*Wait)) Wait {
		o := w
		f(&o)
		return o
	}
	for name, o := range map[string]Wait{
		"detail": with(func(o *Wait) { o.Detail = "e" }),
		"limit":  with(func(o *Wait) { o.Limit = 2 }),
	} {
		if o.Key() != w.Key() || o.Equal(w) {
			t.Errorf("another %s: key %q and equal %t, want the key %q and not equal", name, o.Key(), o.Equal(w), w.Key())
		}
	}
	keys := map[string]string{w.Key(): "the wait itself"}
	for name, o := range map[string]Wait{
		"kind":       with(func(o *Wait) { o.Kind = WaitParent }),
		"ref":        with(func(o *Wait) { o.Ref = "s" }),
		"tasks":      with(func(o *Wait) { o.Tasks = []string{"g1/a"} }),
		"task list":  with(func(o *Wait) { o.Tasks = []string{"g1/a,g1/b"} }),
		"head":       with(func(o *Wait) { o.Head = "i" }),
		"base":       with(func(o *Wait) { o.Base = "c" }),
		"for":        with(func(o *Wait) { o.For = "g" }),
		"moved text": with(func(o *Wait) { o.Ref, o.Head = `r" head="h`, "" }),
	} {
		if was, ok := keys[o.Key()]; ok || o.Equal(w) {
			t.Errorf("another %s: key %q is that of %q, or the waits are equal", name, o.Key(), was)
		}
		keys[o.Key()] = name
	}
	if !w.Equal(with(func(*Wait) {})) || w.IsZero() || !(Wait{Tasks: []string{}}).IsZero() {
		t.Error("Equal or IsZero is wrong for an equal, a set or an empty wait")
	}
}
