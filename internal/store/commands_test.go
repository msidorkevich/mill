package store

import (
	"context"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
)

// kwQueue queues work of kind on task at at and fails the test on an error.
func kwQueue(t *testing.T, s *Store, kind, task string, at time.Time) (int64, bool) {
	t.Helper()
	id, queued, err := s.QueueCommand(context.Background(), QueueSpec{Kind: kind, TaskID: task, Reason: "reason " + task}, at)
	if err != nil {
		t.Fatalf("QueueCommand(%s, %s): %v", kind, task, err)
	}
	return id, queued
}

// kwStart marks item id running for owner at at, as a worker taking it would.
func kwStart(t *testing.T, s *Store, id int64, owner string, at time.Time) {
	t.Helper()
	res, err := s.DB().Exec(`UPDATE commands SET status = 'running', holder = ?, started_at = ? WHERE id = ?`,
		owner, at.UTC().Format(timeLayout), id)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("start keeper work %d: %d rows, %v", id, n, err)
	}
}

func kwIDs(ws []Command) []int64 {
	ids := []int64{}
	for _, w := range ws {
		ids = append(ids, w.ID)
	}
	return ids
}

func TestCommandMigrationAddsTableToAnExistingDatabase(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	i := -1
	for n, m := range migrations[:LatestVersion] {
		if strings.Contains(m.SQL, "CREATE TABLE IF NOT EXISTS keeper_work ") {
			i = n
		}
	}
	if i < 0 || !migrations[i].Additive {
		t.Fatalf("no additive migration creates keeper_work (found at index %d)", i)
	}
	old, err := openWith(ctx, path, migrations[:i])
	if err != nil {
		t.Fatal(err)
	}
	if err := old.Close(); err != nil {
		t.Fatal(err)
	}
	st := repoScopeOpen(t, path, Repo{}, nil)
	if v, err := st.SchemaVersion(ctx); err != nil || v != LatestVersion {
		t.Fatalf("schema version = %d, %v; want %d", v, err, LatestVersion)
	}
	ws, err := st.CommandQueue(ctx)
	if err != nil {
		t.Fatalf("CommandQueue after migrating an older database: %v", err)
	}
	if len(ws) != 0 {
		t.Errorf("queue = %+v, want empty", ws)
	}
}

func TestCommandQueueTwiceWhileQueuedReturnsTheSameItem(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	id, queued := kwQueue(t, st.a, CommandCIFix, "a-run", at)
	if !queued {
		t.Fatal("first QueueCommand: queued = false, want true")
	}
	id2, queued2 := kwQueue(t, st.a, CommandCIFix, "a-run", at.Add(time.Minute))
	if id2 != id || queued2 {
		t.Errorf("second QueueCommand = (%d, %v), want (%d, false)", id2, queued2, id)
	}
	// Another kind on the same task is another item.
	if id3, queued3 := kwQueue(t, st.a, CommandKeeperGate, "a-run", at); id3 == id || !queued3 {
		t.Errorf("QueueCommand of another kind = (%d, %v), want a new item", id3, queued3)
	}
	ws, err := st.a.CommandQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 2 {
		t.Fatalf("queue = %+v, want 2 items", ws)
	}
	w := ws[0]
	if w.ID != id || w.Kind != CommandCIFix || w.TaskID != "a-run" || w.Reason != "reason a-run" ||
		w.State != CommandQueued || !w.QueuedAt.Equal(at) || !w.StartedAt.IsZero() || !w.EndedAt.IsZero() {
		t.Errorf("queued item = %+v", w)
	}
}

func TestCommandQueueTwiceWhileRunningReturnsTheRunningItem(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	id, _ := kwQueue(t, st.a, CommandKeeperGate, "a-run", at)
	kwStart(t, st.a, id, "worker", at.Add(time.Second))
	if id2, queued := kwQueue(t, st.a, CommandKeeperGate, "a-run", at.Add(time.Minute)); id2 != id || queued {
		t.Errorf("QueueCommand while running = (%d, %v), want (%d, false)", id2, queued, id)
	}
}

func TestCommandQueueAgainAfterFinishAddsANewItem(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	id, _ := kwQueue(t, st.a, CommandKeeperGate, "a-run", at)
	kwStart(t, st.a, id, "worker", at)
	if err := st.a.FinishCommand(ctx, id, CommandDone, "passed", "", at.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	if id2, queued := kwQueue(t, st.a, CommandKeeperGate, "a-run", at.Add(2*time.Minute)); id2 == id || !queued {
		t.Errorf("QueueCommand after finish = (%d, %v), want a new item", id2, queued)
	}
}

func TestCommandQueueRejectsUnknownKind(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	_, _, err := st.a.QueueCommand(context.Background(), QueueSpec{Kind: "deploy", TaskID: "a-run", Reason: ""}, fixed)
	if err == nil || !strings.Contains(err.Error(), "deploy") {
		t.Errorf("QueueCommand(deploy) error = %v, want one naming the kind", err)
	}
}

func TestCommandQueueListsActiveItemsOfTheRepositoryOldestFirst(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	t0 := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	newer, _ := kwQueue(t, st.a, CommandKeeperGate, "a-run", t0.Add(3*time.Minute))
	older, _ := kwQueue(t, st.a, CommandCIFix, "a-pending", t0.Add(time.Minute))
	running, _ := kwQueue(t, st.a, CommandCIFix, "a-rev", t0.Add(2*time.Minute))
	kwStart(t, st.a, running, "worker", t0.Add(4*time.Minute))
	finished, _ := kwQueue(t, st.a, CommandKeeperGate, "a-rev", t0)
	kwStart(t, st.a, finished, "worker", t0)
	if err := st.a.FinishCommand(ctx, finished, CommandFailed, "gate failed", "", t0.Add(5*time.Minute)); err != nil {
		t.Fatal(err)
	}
	other, _ := kwQueue(t, st.b, CommandKeeperGate, "b-run", t0)

	ws, err := st.a.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []int64{older, running, newer}
	if got := kwIDs(ws); !reflect.DeepEqual(got, want) {
		t.Fatalf("queue of A = %v, want %v (oldest first, no finished item, no item of B)", got, want)
	}
	if w := ws[1]; w.State != CommandRunning || w.Holder != "worker" || !w.StartedAt.Equal(t0.Add(4*time.Minute)) {
		t.Errorf("running item = %+v", w)
	}
	wsB, err := st.b.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if got := kwIDs(wsB); len(got) != 1 || got[0] != other {
		t.Errorf("queue of B = %v, want [%d]", got, other)
	}
}

func TestCommandFinishRecordsStateOutcomeAndEnd(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	at := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	id, _ := kwQueue(t, st.a, CommandCIFix, "a-run", at)
	kwStart(t, st.a, id, "worker", at)
	end := at.Add(time.Hour)
	if err := st.a.FinishCommand(ctx, id, CommandFailed, "could not fix", "", end); err != nil {
		t.Fatal(err)
	}
	var state, outcome, endedAt string
	if err := st.a.DB().QueryRow(`SELECT status, outcome, ended_at FROM commands WHERE id = ?`, id).Scan(&state, &outcome, &endedAt); err != nil {
		t.Fatal(err)
	}
	if state != CommandFailed || outcome != "could not fix" || endedAt != end.Format(timeLayout) {
		t.Errorf("finished row = (%s, %q, %s)", state, outcome, endedAt)
	}
}

func TestCommandFinishRejectsAStateOtherThanDoneOrFailed(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.a, CommandKeeperGate, "a-run", fixed)
	kwStart(t, st.a, id, "worker", fixed)
	for _, state := range []string{CommandQueued, CommandRunning, "cancelled", ""} {
		err := st.a.FinishCommand(ctx, id, state, "", "", fixed)
		if err == nil || !strings.Contains(err.Error(), "command "+strconv.FormatInt(id, 10)) {
			t.Errorf("FinishCommand(%q) error = %v, want one naming item %d", state, err, id)
		}
	}
	ws, err := st.a.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 || ws[0].State != CommandRunning {
		t.Errorf("queue = %+v, want the item still running", ws)
	}
}

func TestCommandFinishRejectsAnItemNotRunning(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	queued, _ := kwQueue(t, st.a, CommandKeeperGate, "a-run", fixed)
	done, _ := kwQueue(t, st.a, CommandCIFix, "a-run", fixed)
	kwStart(t, st.a, done, "worker", fixed)
	if err := st.a.FinishCommand(ctx, done, CommandDone, "ok", "", fixed); err != nil {
		t.Fatal(err)
	}
	other, _ := kwQueue(t, st.b, CommandKeeperGate, "b-run", fixed)
	kwStart(t, st.b, other, "worker", fixed)
	for _, c := range []struct {
		name string
		id   int64
		want string
	}{
		{"queued", queued, "is queued"},
		{"done", done, "is done"},
		{"unknown", 9999, "no such command"},
		{"other repository", other, "no such command"},
	} {
		err := st.a.FinishCommand(ctx, c.id, CommandDone, "", "", fixed)
		if err == nil || !strings.Contains(err.Error(), "command "+strconv.FormatInt(c.id, 10)) || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: FinishCommand error = %v, want one naming item %d and %q", c.name, err, c.id, c.want)
		}
	}
	var state string
	if err := st.a.DB().QueryRow(`SELECT status FROM commands WHERE id = ?`, queued).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != CommandQueued {
		t.Errorf("queued item state = %s after a rejected finish, want queued", state)
	}
}

func TestCommandRequeueGivesARunningItemBackAndReleasesItsClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.a, CommandCIFix, "a-run", fixed)
	w, ok, err := st.a.ClaimCommand(ctx, NewClaimer("first"), fixed)
	if err != nil || !ok || w.ID != id {
		t.Fatalf("ClaimCommand = %+v %v %v, want item %d", w, ok, err, id)
	}
	if err := st.a.RequeueCommand(ctx, id); err != nil {
		t.Fatal(err)
	}
	ws, err := st.a.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(ws) != 1 || ws[0].State != CommandQueued || ws[0].Holder != "" || !ws[0].StartedAt.IsZero() {
		t.Fatalf("queue = %+v, want the item queued with no owner or start", ws)
	}
	// The first claimer's process is alive: only a released claim lets another take the item.
	w, ok, err = st.a.ClaimCommand(ctx, NewClaimer("second"), fixed)
	if err != nil || !ok || w.ID != id {
		t.Fatalf("second ClaimCommand = %+v %v %v, want item %d", w, ok, err, id)
	}
	if err := st.a.RequeueCommand(ctx, 9999); err == nil || !strings.Contains(err.Error(), "no such keeper work") {
		t.Errorf("RequeueCommand(unknown) error = %v, want no such keeper work", err)
	}
	if err := st.a.RequeueCommand(ctx, id); err != nil {
		t.Fatal(err)
	}
	if err := st.a.RequeueCommand(ctx, id); err == nil || !strings.Contains(err.Error(), "is queued") {
		t.Errorf("RequeueCommand(queued) error = %v, want one saying it is queued", err)
	}
}

func TestCommandQueueAcceptsRetryHeldAndClaimReturnsIt(t *testing.T) {
	t.Parallel()
	s := claimStore(t, nil, "a")
	id, queued := kwQueue(t, s, CommandRetryHeld, "a", kwcAt)
	if !queued {
		t.Fatal("QueueCommand(retry-held): queued = false, want true")
	}
	w, ok := kwcClaim(t, s, kwcClaimer(101), kwcAt.Add(time.Minute))
	if !ok {
		t.Fatal("ClaimCommand took nothing; want the retry-held item")
	}
	if w.ID != id || w.Kind != CommandRetryHeld || w.TaskID != "a" || w.State != CommandRunning {
		t.Errorf("claimed %+v, want item %d (retry-held on a, running)", w, id)
	}
}
