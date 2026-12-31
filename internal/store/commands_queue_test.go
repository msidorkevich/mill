package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// cqDump renders every row of every table but commands, task_claims and sqlite_sequence.
func cqDump(t *testing.T, s *Store) string {
	t.Helper()
	rows, err := s.DB().Query(`SELECT name FROM sqlite_master WHERE type = 'table'
		AND name NOT IN ('commands', 'task_claims', 'sqlite_sequence') ORDER BY name`)
	if err != nil {
		t.Fatal(err)
	}
	var tables []string
	for rows.Next() {
		var n string
		if err := rows.Scan(&n); err != nil {
			t.Fatal(err)
		}
		tables = append(tables, n)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	rows.Close()
	var b strings.Builder
	for _, table := range tables {
		b.WriteString(cqRows(t, s, `SELECT * FROM "`+table+`" ORDER BY rowid`, table))
	}
	return b.String()
}

// cqRows renders the rows query returns, under the heading name.
func cqRows(t *testing.T, s *Store, query, name string) string {
	t.Helper()
	rows, err := s.DB().Query(query)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	b.WriteString(name + ":\n")
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%v\n", vals)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestCommandQueueSameKeyReturnsTheActiveCommandUntilItEnds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	spec := QueueSpec{Kind: CommandGate, TaskID: "a-run", Key: "gate a-run at abc", Input: json.RawMessage(`{"sha":"abc"}`), Priority: 3}
	first, queued, err := st.a.QueueCommand(ctx, spec, fixed)
	if err != nil || !queued {
		t.Fatalf("QueueCommand = (%d, %v, %v), want a queued command", first, queued, err)
	}
	if id, queued, err := st.a.QueueCommand(ctx, spec, fixed.Add(time.Second)); err != nil || queued || id != first {
		t.Fatalf("QueueCommand while queued = (%d, %v, %v), want (%d, false, nil)", id, queued, err, first)
	}
	kwStart(t, st.a, first, "worker", fixed)
	if id, queued, err := st.a.QueueCommand(ctx, spec, fixed.Add(2*time.Second)); err != nil || queued || id != first {
		t.Fatalf("QueueCommand while running = (%d, %v, %v), want (%d, false, nil)", id, queued, err, first)
	}
	if err := st.a.FinishCommand(ctx, first, CommandDone, "passed", "", fixed.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	id, queued, err := st.a.QueueCommand(ctx, spec, fixed.Add(4*time.Second))
	if err != nil || !queued || id == first {
		t.Fatalf("QueueCommand after the end = (%d, %v, %v), want a new command", id, queued, err)
	}
	c, err := st.a.CommandByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Key != spec.Key || string(c.Input) != `{"sha":"abc"}` || c.Priority != 3 || c.State != CommandQueued {
		t.Errorf("CommandByID = %+v, want the key, input and priority queued", c)
	}
}

func TestCommandQueueKeyDefaultsToKindAndTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.a, CommandCIFix, "a-run", fixed)
	c, err := st.a.CommandByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Key != "ci-fix a-run" || string(c.Input) != "{}" {
		t.Errorf("CommandByID = key %q, input %s; want key %q and input {}", c.Key, c.Input, "ci-fix a-run")
	}
}

func TestCommandSkipEndsARunningCommandAndReleasesOnlyItsClaim(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.a, CommandRetryHeld, "a-run", fixed)
	c := kwcClaimer(1)
	if w, ok := kwcClaim(t, st.a, c, fixed); !ok || w.ID != id {
		t.Fatalf("ClaimCommand = %+v, %v; want command %d", w, ok, id)
	}
	if _, err := st.a.DB().Exec(`INSERT INTO task_claims (task_id, owner, pid, command, executable, claimed_at)
		VALUES ('a-pending', 'someone', 7, 'run', 'mill', ?)`, fixed.UTC().Format(timeLayout)); err != nil {
		t.Fatal(err)
	}
	other, _ := kwQueue(t, st.a, CommandCIFix, "a-pending", fixed)
	before := cqDump(t, st.a)
	commandsBefore := cqRows(t, st.a, `SELECT * FROM commands WHERE id != `+fmt.Sprint(id)+` ORDER BY id`, "commands")

	end := fixed.Add(time.Minute)
	if err := st.a.SkipCommand(ctx, id, "the tree moved on", end); err != nil {
		t.Fatal(err)
	}
	got, err := st.a.CommandByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != CommandSkipped || got.Outcome != "the tree moved on" || !got.EndedAt.Equal(end) {
		t.Errorf("skipped command = %+v, want skipped with the reason as outcome, ended at %v", got, end)
	}
	if owner := kwcClaimOwner(t, st.a, "a-run"); owner != "" {
		t.Errorf("claim on a-run held by %q after the skip, want released", owner)
	}
	if owner := kwcClaimOwner(t, st.a, "a-pending"); owner != "someone" {
		t.Errorf("claim on a-pending held by %q, want someone's claim untouched", owner)
	}
	if after := cqDump(t, st.a); after != before {
		t.Errorf("SkipCommand changed other tables:\nbefore:\n%s\nafter:\n%s", before, after)
	}
	if after := cqRows(t, st.a, `SELECT * FROM commands WHERE id != `+fmt.Sprint(id)+` ORDER BY id`, "commands"); after != commandsBefore {
		t.Errorf("SkipCommand changed other commands (%d among them):\nbefore:\n%s\nafter:\n%s", other, commandsBefore, after)
	}
	if err := st.a.SkipCommand(ctx, id, "again", end); err == nil || !strings.Contains(err.Error(), "is skipped") {
		t.Errorf("SkipCommand of a skipped command error = %v, want one saying it is skipped", err)
	}
}

func TestCommandFinishStoresTheResultRef(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	id, _ := kwQueue(t, st.a, CommandGate, "a-run", fixed)
	kwStart(t, st.a, id, "worker", fixed)
	if err := st.a.FinishCommand(ctx, id, CommandDone, "passed", "gates/7/result.json", fixed.Add(time.Minute)); err != nil {
		t.Fatal(err)
	}
	c, err := st.a.CommandByID(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if c.ResultRef != "gates/7/result.json" || c.State != CommandDone {
		t.Errorf("CommandByID = %+v, want done with result ref gates/7/result.json", c)
	}
	if _, err := st.b.CommandByID(ctx, id); !errors.Is(err, ErrNotFound) {
		t.Errorf("CommandByID from another repository error = %v, want ErrNotFound", err)
	}
}

func TestCommandGateWithoutATaskIsARepositoryCommandOfItsRepositoryOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	st := repoScopeSetup(t, nil)
	id, queued, err := st.a.QueueCommand(ctx, QueueSpec{Kind: CommandGate, Key: "gate combined"}, fixed)
	if err != nil || !queued {
		t.Fatalf("QueueCommand(repository gate) = (%d, %v, %v), want queued", id, queued, err)
	}
	// The same key in another repository is another command.
	idB, queued, err := st.b.QueueCommand(ctx, QueueSpec{Kind: CommandGate, Key: "gate combined"}, fixed)
	if err != nil || !queued || idB == id {
		t.Fatalf("QueueCommand(repository gate of b) = (%d, %v, %v), want a second queued command", idB, queued, err)
	}
	qa, err := st.a.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(qa) != 1 || qa[0].ID != id || qa[0].TaskID != "" {
		t.Errorf("queue of a = %+v, want only repository command %d", qa, id)
	}
	qb, err := st.b.CommandQueue(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(qb) != 1 || qb[0].ID != idB {
		t.Errorf("queue of b = %+v, want only repository command %d", qb, idB)
	}
	if _, _, err := st.a.QueueCommand(ctx, QueueSpec{Kind: CommandCIFix}, fixed); err == nil || !strings.Contains(err.Error(), "task id is empty") {
		t.Errorf("QueueCommand(ci-fix without a task) error = %v, want one saying the task id is empty", err)
	}
}

func TestQueueCommandRejectsRemovedKeeperGateKind(t *testing.T) {
	t.Parallel()
	st := repoScopeSetup(t, nil)
	_, _, err := st.a.QueueCommand(context.Background(), QueueSpec{Kind: "keeper-gate", TaskID: "a-run", Reason: "r"}, time.Now())
	if err == nil {
		t.Fatal("QueueCommand accepted kind keeper-gate, want an error")
	}
	for _, want := range []string{CommandCIFix, CommandRetryHeld, CommandGate} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not list kind %q", err, want)
		}
	}
}
