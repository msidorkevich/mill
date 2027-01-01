package nowrun

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/waits"
)

var (
	t0  = time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	now = t0.Add(3*time.Minute + 4*time.Second)
)

// openStore opens a temporary store with a fixed clock in which every claim is alive.
func openStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return t0 },
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func addTasks(t *testing.T, s *store.Store, ids ...string) {
	t.Helper()
	for _, id := range ids {
		if err := s.CreateTask(context.Background(), taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement",
			Spec: id, Acceptance: []string{id}, Checks: []string{}, Owns: []string{id + ".txt"}, Size: "S"}); err != nil {
			t.Fatalf("create task %s: %v", id, err)
		}
	}
}

// agentSlot is the wait of a pending task for one of two agent slots, agentSlotLine what its line says.
var agentSlot = store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, Limit: 2}

const agentSlotLine = "until an agent slot is free (max_parallel = 2)"

func setWait(t *testing.T, s *store.Store, id string, w store.Wait) {
	t.Helper()
	if err := s.SetWait(context.Background(), id, w); err != nil {
		t.Fatalf("set the wait of %s: %v", id, err)
	}
}

// gated gives id status and a branch at head h-<id> that passed its gate there, published at
// sha ("" for not published).
func gated(t *testing.T, s *store.Store, id, status, sha string) {
	t.Helper()
	b := store.Branch{TaskID: id, Name: "mill/" + id, HeadSHA: "h-" + id, GateSHA: "h-" + id, PublishedSHA: sha}
	if err := s.SaveBranch(context.Background(), b); err != nil {
		t.Fatalf("save the branch of %s: %v", id, err)
	}
	storetest.SetStatus(t, s, id, status)
}

// wantLines checks the lines of every row of s with waits judged by w.
func wantLines(t *testing.T, s *store.Store, w waits.Options, want ...string) {
	t.Helper()
	got := lines(rows(t, s, Options{QueuedWaits: noWaits, Waits: w}))
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func noWaits(context.Context) (map[int64]string, error) { return nil, nil }

// rows are the rows of s without the header rows of their groups.
func rows(t *testing.T, s *store.Store, o Options) []Row {
	t.Helper()
	return slices.DeleteFunc(grouped(t, s, o), func(r Row) bool { return r.Kind == KindHeader })
}

// grouped are the rows of s with the header rows of their groups.
func grouped(t *testing.T, s *store.Store, o Options) []Row {
	t.Helper()
	got, err := Rows(context.Background(), s, o)
	if err != nil {
		t.Fatalf("Rows: %v", err)
	}
	return got
}

func lines(rs []Row) []string {
	var out []string
	for _, r := range rs {
		out = append(out, Line(r, now))
	}
	return out
}

func claim(t *testing.T, s *store.Store, command string, pid int, ids ...string) store.Claimer {
	t.Helper()
	c := store.Claimer{Owner: command + "-owner", PID: pid, Command: command, Executable: "mill"}
	if err := s.ClaimTasks(context.Background(), c, ids); err != nil {
		t.Fatalf("claim %v: %v", ids, err)
	}
	return c
}

func queue(t *testing.T, s *store.Store, kind, task string) int64 {
	t.Helper()
	id, _, err := s.QueueCommand(context.Background(), store.QueueSpec{Kind: kind, TaskID: task}, t0)
	if err != nil {
		t.Fatalf("queue %s %s: %v", kind, task, err)
	}
	return id
}

func TestRowsListsEverySource(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b", "c", "d")
	if _, err := s.StartAttempt(ctx, "a", 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	queue(t, s, store.CommandGate, "d")
	claim(t, s, "sync", 4242, "c")
	setWait(t, s, "b", agentSlot)
	got := rows(t, s, Options{QueuedWaits: noWaits})
	want := []string{
		"a  implementer #1  running 3m04s",
		"c  claimed by sync (pid 4242): -  held 3m04s",
		"b  " + agentSlotLine,
		"gate d  queued 3m04s",
	}
	if strings.Join(lines(got), "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(lines(got), "\n"), strings.Join(want, "\n"))
	}
	kinds := []Kind{KindAgent, KindOperation, KindWait, KindCommand}
	for i, r := range got {
		if r.Kind != kinds[i] {
			t.Errorf("row %d kind = %s, want %s", i, r.Kind, kinds[i])
		}
	}
}

func TestRowsSortsBlockedByTask(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "b", "a")
	queue(t, s, store.CommandGate, "b")
	queue(t, s, store.CommandGate, "a")
	queue(t, s, store.CommandGate, "")
	got := rows(t, s, Options{QueuedWaits: noWaits})
	var ids []string
	for _, r := range got {
		ids = append(ids, r.TaskID)
	}
	if strings.Join(ids, ",") != ",a,b" {
		t.Fatalf("task order = %q, want \",a,b\"", ids)
	}
	if l := Line(got[0], now); l != "gate repo  queued 3m04s" {
		t.Fatalf("repository command line = %q", l)
	}
}

func TestRowsQueuedGateCarriesQueuedWaitsReason(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "a")
	id := queue(t, s, store.CommandGate, "a")
	waits := func(context.Context) (map[int64]string, error) {
		return map[int64]string{id: "a gate slot (2 of 2 busy)"}, nil
	}
	got := rows(t, s, Options{QueuedWaits: waits})
	if len(got) != 1 || got[0].Kind != KindCommand || got[0].Waits != "a gate slot (2 of 2 busy)" || !got[0].Since.Equal(t0) {
		t.Fatalf("rows = %+v, want one queued gate row waiting for a gate slot since %v", got, t0)
	}
	if l := Line(got[0], now); l != "gate a  queued 3m04s  waits: a gate slot (2 of 2 busy)" {
		t.Fatalf("line = %q", l)
	}
}

func TestRowsClaimedUnstartedCommandCarriesWaitingNote(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a")
	queue(t, s, store.CommandGate, "a")
	c := store.Claimer{Owner: "keep-owner", PID: 77, Command: "keep", Executable: "mill"}
	claimedAt := t0.Add(time.Minute)
	cmd, ok, err := s.ClaimCommandPending(ctx, c, claimedAt)
	if err != nil || !ok {
		t.Fatalf("claim command: ok=%v err=%v", ok, err)
	}
	if err := s.SetCommandWaiting(ctx, cmd.ID, c.Owner, "the load to drop"); err != nil {
		t.Fatal(err)
	}
	waits := func(context.Context) (map[int64]string, error) {
		return map[int64]string{cmd.ID: "not this one"}, nil
	}
	got := rows(t, s, Options{QueuedWaits: waits})
	if len(got) != 1 {
		t.Fatalf("rows = %+v, want one command row", got)
	}
	r := got[0]
	if r.Waits != "the load to drop" || r.Holder != c.Owner || !r.Since.Equal(claimedAt) {
		t.Fatalf("row = %+v, want the waiting note, holder %s and since the claim", r, c.Owner)
	}
	want := "gate a  running 2m04s  holder keep-owner  waits: the load to drop"
	if l := Line(r, now); l != want {
		t.Fatalf("line = %q, want %q", l, want)
	}
	startedAt := t0.Add(2 * time.Minute)
	if err := s.StartCommand(ctx, cmd.ID, c.Owner, startedAt); err != nil {
		t.Fatal(err)
	}
	got = rows(t, s, Options{QueuedWaits: waits})
	if len(got) != 1 || got[0].Waits != "" || !got[0].Since.Equal(startedAt) {
		t.Fatalf("rows after start = %+v, want no wait, since the start", got)
	}
}

func TestRowsNilQueuedWaitsIsError(t *testing.T) {
	s := openStore(t)
	_, err := Rows(context.Background(), s, Options{})
	if err == nil || !strings.Contains(err.Error(), "QueuedWaits") || !strings.Contains(err.Error(), "pass") {
		t.Fatalf("err = %v, want an error that says to pass QueuedWaits", err)
	}
}

func TestRowsQueuedWaitsErrorNamesCommandsSource(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "a")
	queue(t, s, store.CommandGate, "a")
	_, err := Rows(context.Background(), s, Options{QueuedWaits: func(context.Context) (map[int64]string, error) {
		return nil, errors.New("boom")
	}})
	if err == nil || !strings.Contains(err.Error(), "commands") || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("err = %v, want one naming the commands source", err)
	}
}

func TestRowsAgentRowShowsRoleAndAttempt(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "a")
	if _, err := s.StartAttempt(context.Background(), "a", 2, "verifier"); err != nil {
		t.Fatal(err)
	}
	got := rows(t, s, Options{QueuedWaits: noWaits})
	if len(got) != 1 || got[0].Kind != KindAgent || got[0].What != "verifier" || got[0].State != "#2" || !got[0].Since.Equal(t0) {
		t.Fatalf("rows = %+v, want one verifier #2 agent row", got)
	}
	if l := Line(got[0], now); l != "a  verifier #2  running 3m04s" {
		t.Fatalf("line = %q", l)
	}
}

func TestRowsOperationShowsMovePhaseAsStep(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b")
	c := claim(t, s, "sync", 4242, "a", "b")
	if err := s.SetClaimActivity(ctx, c, "a", "moving it"); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMovePhase(ctx, "a", "resolving conflicts in a.go", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, c, "b", "publishing"); err != nil {
		t.Fatal(err)
	}
	got := lines(rows(t, s, Options{QueuedWaits: noWaits}))
	want := []string{
		"a  claimed by sync (pid 4242): resolving conflicts in a.go  held 3m04s",
		"b  claimed by sync (pid 4242): publishing  held 3m04s",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRowsClaimedTaskWithCommandHasNoOperationRow(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "a")
	claim(t, s, "keep", 99, "a")
	queue(t, s, store.CommandGate, "a")
	got := rows(t, s, Options{QueuedWaits: noWaits})
	if len(got) != 1 || got[0].Kind != KindCommand {
		t.Fatalf("rows = %+v, want only the command row of a", got)
	}
}

func TestRowsCombinedCheckWaitNamesOtherTasks(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "g1/a", "g1/b", "g1/c")
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		gated(t, s, id, store.TaskPublished, "")
	}
	w := store.Wait{Kind: store.WaitCombined, Tasks: []string{"g1/b", "g1/c"}, Head: "h-g1/a", Base: "base1", Detail: "a.go"}
	setWait(t, s, "g1/a", w)
	got := rows(t, s, Options{QueuedWaits: noWaits})
	if len(got) != 1 || got[0].Kind != KindWait || got[0].State != store.TaskPublished || got[0].Dead || !got[0].Wait.Equal(w) {
		t.Fatalf("rows = %+v, want one live wait row with the wait %+v", got, w)
	}
	want := "g1/a  until a combined check with g1/b, g1/c passes (both change a.go)"
	if l := Line(got[0], now); l != want {
		t.Fatalf("line = %q, want %q", l, want)
	}
}

func TestRowsBlockedTaskWaitsOnBudgetOrOperator(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b", "c")
	// What is recorded to clear the block decides, whatever its reason says.
	for id, b := range map[string]struct {
		reason string
		clear  store.BlockClear
	}{
		"a": {"no money for another run", store.BlockClear{Kind: store.ClearBudget, Ref: "a"}},
		"b": {"no money in the goal", store.BlockClear{Kind: store.ClearBudget, Ref: "g1"}},
		"c": {"task budget cannot cover the tests", store.BlockClear{Kind: store.ClearOperator}},
	} {
		if err := s.BlockWithClear(ctx, id, b.reason, b.clear); err != nil {
			t.Fatal(err)
		}
	}
	wantLines(t, s, waits.Options{},
		"a  grant budget: mill task grant a",
		"b  raise [budget.goal] of g1 in .mill/config.toml, then run: mill task retry b",
		"c  blocked: task budget cannot cover the tests; resolve it, then run: mill task retry c",
	)
}

func TestRowsBlockedTaskNamesWhatClearsItWhenSelfClearing(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b", "c")
	// a clears when g1/x lands; b has a recorded operator-only block; c has no branch and its
	// reason derives a self-clearing condition (the API and origin being unreachable).
	for id, reason := range map[string]string{
		"a": "verifier rejected the change twice",
		"b": "verifier rejected the change twice",
		"c": "unreachable: ENOTFOUND; mill resumes when it is reachable",
	} {
		if err := s.SetTaskStatus(ctx, id, store.TaskBlocked, "", reason); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.SetBlockClear(ctx, "a", store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/x"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBlockClear(ctx, "b", store.BlockClear{Kind: store.ClearOperator}); err != nil {
		t.Fatal(err)
	}
	got := lines(rows(t, s, Options{QueuedWaits: noWaits}))
	want := []string{
		"a  blocked, clears when g1/x lands; to go on before that: mill task retry a",
		"b  blocked: verifier rejected the change twice; resolve it, then run: mill task retry b",
		"c  blocked, clears when the API and origin are reachable; to go on before that: mill task retry c",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRowsGateSlotClaimGivesOneWaitRow(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "a", "b")
	claim(t, s, "sync", 4242, "a", "b")
	for _, id := range []string{"a", "b"} {
		if err := s.SetMovePhase(ctx, id, store.MovePhaseWaitingForSlot, ""); err != nil {
			t.Fatal(err)
		}
	}
	// b also has a recorded wait: it gets that row only.
	setWait(t, s, "b", agentSlot)
	var got []string
	for _, r := range rows(t, s, Options{QueuedWaits: noWaits}) {
		if r.Kind == KindWait {
			got = append(got, Line(r, now))
		}
	}
	want := []string{"a  until a gate slot is free", "b  " + agentSlotLine}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("wait lines:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestRowsApprovedQueuedTaskHasWaitRow(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	addTasks(t, s, "g1/a", "g1/b")
	gated(t, s, "g1/a", store.TaskVerified, "")
	if err := s.ApproveTask(ctx, "g1/a", 1); err != nil {
		t.Fatal(err)
	}
	w := store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/b"}}
	if _, err := s.RecordApprovalWait(ctx, "g1/a", 1, w); err != nil {
		t.Fatal(err)
	}
	wantLines(t, s, waits.Options{}, "g1/a  until g1/b lands")
}

func event(t *testing.T, s *store.Store, kind, id string, data any) {
	t.Helper()
	if _, err := s.AppendEvent(context.Background(), kind, "", id, data); err != nil {
		t.Fatalf("append the %s event of %s: %v", kind, id, err)
	}
}

func TestRowsDeadWaitForCIRunHasRowAfterGrace(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "g1/a")
	gated(t, s, "g1/a", store.TaskPublished, "abcdef0123")
	event(t, s, "task-published", "g1/a", map[string]any{"sha": "abcdef0123"})
	o := waits.Options{Now: func() time.Time { return now }, CIStartGrace: now.Sub(t0)}
	wantLines(t, s, o)
	o.CIStartGrace = time.Minute
	wantLines(t, s, o, "g1/a  waits for the CI of abcdef01, but no run started since its push")
}

func TestRowsDeadWaitForMergeHasRow(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "g1/a", "g1/b")
	gated(t, s, "g1/a", store.TaskPublished, "abcdef0123")
	setWait(t, s, "g1/a", store.Wait{Kind: store.WaitPRMerge, Tasks: []string{"g1/b"}})
	wantLines(t, s, waits.Options{})
	storetest.SetStatus(t, s, "g1/b", store.TaskLanded)
	wantLines(t, s, waits.Options{}, "g1/a  waits for the PR of g1/b to merge, but it landed")
}

func TestRowsDeadWaitForParentToLandHasRowWhenPublished(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "g1/a", "g1/b")
	gated(t, s, "g1/b", store.TaskPublished, "abcdef0123")
	setWait(t, s, "g1/b", store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/a"}})
	wantLines(t, s, waits.Options{})
	storetest.SetStatus(t, s, "g1/a", store.TaskLanded)
	wantLines(t, s, waits.Options{}, "g1/b  waits for g1/a to land, but it landed")
}

func TestRowsDeadWaitForGateSaysNoneIsQueued(t *testing.T) {
	s := openStore(t)
	addTasks(t, s, "g1/a")
	w := store.Wait{Kind: store.WaitCommand, For: store.CommandGate, Head: "abcdef0123"}
	gated(t, s, "g1/a", store.TaskPublished, "abcdef0123")
	setWait(t, s, "g1/a", w)
	got := rows(t, s, Options{QueuedWaits: noWaits})
	if len(got) != 1 || !got[0].Dead || !got[0].Wait.Equal(w) {
		t.Fatalf("rows = %+v, want one dead wait row with the wait %+v", got, w)
	}
	wantLines(t, s, waits.Options{}, "g1/a  waits for a re-gate, but no gate is queued")
}

func TestLineFormatsCommandRows(t *testing.T) {
	for _, tc := range []struct {
		r    Row
		want string
	}{
		{Row{Kind: KindCommand, What: "gate", State: "queued", Since: t0}, "gate repo  queued 3m04s"},
		{Row{Kind: KindCommand, TaskID: "g1/a", What: "ci-fix", State: "running", Holder: "h1", Since: t0},
			"ci-fix g1/a  running 3m04s  holder h1"},
		{Row{Kind: KindCommand, TaskID: "g1/a", What: "gate", State: "queued", Waits: "a gate slot", Since: t0},
			"gate g1/a  queued 3m04s  waits: a gate slot"},
		{Row{Kind: KindCommand, TaskID: "g1/a", What: "gate", State: "running", Holder: "h", Waits: "w",
			Since: now.Add(-(2*time.Hour + 5*time.Minute + 6*time.Second))}, "gate g1/a  running 2h05m06s  holder h  waits: w"},
	} {
		if got := Line(tc.r, now); got != tc.want {
			t.Errorf("Line(%+v) = %q, want %q", tc.r, got, tc.want)
		}
	}
}

func TestLineFormatsAgentRow(t *testing.T) {
	r := Row{Kind: KindAgent, TaskID: "g1/a", What: "implementer", State: "#3", Since: t0}
	if got := Line(r, now); got != "g1/a  implementer #3  running 3m04s" {
		t.Fatalf("line = %q", got)
	}
}

func TestLineFormatsOperationRowAsWatchClaim(t *testing.T) {
	r := Row{Kind: KindOperation, TaskID: "g1/a", What: "sync", PID: 12, State: "rebasing onto master", Since: t0}
	if got := Line(r, now); got != "g1/a  claimed by sync (pid 12): rebasing onto master  held 3m04s" {
		t.Fatalf("line = %q", got)
	}
	r.State = ""
	if got := Line(r, now); got != "g1/a  claimed by sync (pid 12): -  held 3m04s" {
		t.Fatalf("line without step = %q", got)
	}
	r.State = strings.Repeat("x", 100)
	if got := Line(r, now); got != "g1/a  claimed by sync (pid 12): "+strings.Repeat("x", 79)+"…  held 3m04s" {
		t.Fatalf("line with a long step = %q", got)
	}
}

func TestLineFormatsWaitRowAsWatch(t *testing.T) {
	r := Row{Kind: KindWait, TaskID: "g1/a", Waits: "g1/b to land"}
	if got := Line(r, now); got != "g1/a  waiting: g1/b to land" {
		t.Fatalf("line = %q", got)
	}
}

func TestLineElapsedMatchesWatch(t *testing.T) {
	for d, want := range map[time.Duration]string{
		-time.Second:                              "0m00s",
		59*time.Second + 600*time.Millisecond:     "1m00s",
		time.Hour + 2*time.Minute + 3*time.Second: "1h02m03s",
	} {
		if got := Elapsed(d); got != want {
			t.Errorf("Elapsed(%v) = %q, want %q", d, got, want)
		}
	}
}
