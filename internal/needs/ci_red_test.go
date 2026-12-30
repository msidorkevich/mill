package needs

import (
	"context"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// clockFixture is a fixture whose store clock reads *now.
func clockFixture(t *testing.T, now *atomic.Pointer[time.Time]) *fixture {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return *now.Load() }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return &fixture{t: t, ctx: ctx, s: s}
}

// redCI records a failed ci-status of g1/a at sha with the failing check names.
func redCI(f *fixture, sha string, failing ...string) {
	f.t.Helper()
	checks := []map[string]string{{"name": "lint", "state": "success"}}
	for _, n := range failing {
		checks = append(checks, map[string]string{"name": n, "state": "failure"})
	}
	if _, err := f.s.AppendEvent(f.ctx, cistatus.Event, "g1", "g1/a", map[string]any{"sha": sha, "state": "failure", "checks": checks}); err != nil {
		f.t.Fatal(err)
	}
}

// redCompute is the merge item of g1/a, computed with the store's queued and running
// keeper work.
func redCompute(f *fixture) Item {
	f.t.Helper()
	work, err := f.s.CommandQueue(f.ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true, Commands: work})
	if err != nil {
		f.t.Fatalf("Compute: %v", err)
	}
	var merge []Item
	for _, it := range got {
		if it.Kind == KindMerge {
			merge = append(merge, it)
		}
	}
	if len(merge) != 1 {
		f.t.Fatalf("Compute = %+v, want one merge item", got)
	}
	return merge[0]
}

// redPublished publishes g1/a with its published head at sha.
func redPublished(f *fixture, sha string) {
	f.t.Helper()
	f.publish("g1/a", "main", "")
	f.republish(sha)
}

// republish records a re-publish of g1/a at sha.
func (f *fixture) republish(sha string) {
	f.t.Helper()
	if err := f.s.SaveBranch(f.ctx, store.Branch{TaskID: "g1/a", Name: "mill/g1/a", Base: "main", PublishedRef: "review/g1/a", PublishedSHA: sha}); err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.RecordTaskPublished(f.ctx, "g1", "g1/a", store.TaskPublishedData{Ref: "review/g1/a", Onto: "main", SHA: sha}); err != nil {
		f.t.Fatal(err)
	}
}

const (
	redHead   = "1111111111aaaaaa"
	newHead   = "2222222222bbbbbb"
	newMaster = "3333333333cccccc"
)

func TestNeedsCIRedShowsFailedChecksAtPublishedHead(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	it := redCompute(f)
	if want := "waiting: CI red at 11111111: unit; the keeper's CI fixer takes it"; it.What != want {
		t.Fatalf("What = %q, want %q", it.What, want)
	}
	if !it.Info {
		t.Fatalf("item = %+v, want informational", it)
	}
}

func TestNeedsCIRedNamesChecksOrSaysChecks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead)
	if want := "waiting: CI red at 11111111: checks; the keeper's CI fixer takes it"; redCompute(f).What != want {
		t.Fatalf("What = %q, want %q", redCompute(f).What, want)
	}
	redCI(f, redHead, "a", "b", "c", "d")
	if want := "waiting: CI red at 11111111: a, b, c +1 more; the keeper's CI fixer takes it"; redCompute(f).What != want {
		t.Fatalf("What = %q, want %q", redCompute(f).What, want)
	}
}

func TestNeedsCIRedSaysFixRunningWhileQueuedOrRunning(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	if _, _, err := f.s.QueueCommand(f.ctx, store.QueueSpec{Kind: store.CommandCIFix, TaskID: "g1/a", Reason: "CI failed"}, time.Now()); err != nil {
		t.Fatal(err)
	}
	want := "waiting: CI red at 11111111: unit; CI fix running for unit"
	if got := redCompute(f).What; got != want {
		t.Fatalf("queued: What = %q, want %q", got, want)
	}
	if _, ok, err := f.s.ClaimCommand(f.ctx, store.Claimer{Owner: "o1", PID: 1, Command: "keep", Executable: "mill"}, time.Now()); err != nil || !ok {
		t.Fatalf("ClaimCommand = %v, %v", ok, err)
	}
	if got := redCompute(f).What; got != want {
		t.Fatalf("running: What = %q, want %q", got, want)
	}
}

func TestNeedsCIRedFixFailedNeedsTheOperator(t *testing.T) {
	t.Parallel()
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	var now atomic.Pointer[time.Time]
	now.Store(&at)
	f := clockFixture(t, &now)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	if _, _, err := f.s.QueueCommand(f.ctx, store.QueueSpec{Kind: store.CommandCIFix, TaskID: "g1/a", Reason: "CI failed"}, at); err != nil {
		t.Fatal(err)
	}
	w, ok, err := f.s.ClaimCommand(f.ctx, store.Claimer{Owner: "o1", PID: 1, Command: "keep", Executable: "mill"}, at)
	if err != nil || !ok {
		t.Fatalf("ClaimCommand = %v, %v", ok, err)
	}
	if err := f.s.FinishCommand(f.ctx, w.ID, store.CommandFailed, "agent gave up", "", at.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	it := redCompute(f)
	if want := "waiting: CI red at 11111111: unit; CI fix failed: agent gave up"; it.What != want {
		t.Fatalf("What = %q, want %q", it.What, want)
	}
	if it.Info || it.Command != "mill task show g1/a" {
		t.Fatalf("item = %+v, want not informational with command mill task show g1/a", it)
	}
	// A newer red record is the fixer's again.
	later := at.Add(2 * time.Hour)
	now.Store(&later)
	redCI(f, redHead, "unit")
	if want := "waiting: CI red at 11111111: unit; the keeper's CI fixer takes it"; redCompute(f).What != want {
		t.Fatalf("after newer red: What = %q, want %q", redCompute(f).What, want)
	}
}

func TestNeedsCIRedRetestedOnNewBaseAfterStaleBaseRepublish(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	rec, _, err := cistatus.Latest(f.ctx, f.s, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AppendEvent(f.ctx, "ci-stale-base", "g1", "g1/a", map[string]any{"seq": rec.Seq, "sha": redHead, "target": newMaster}); err != nil {
		t.Fatal(err)
	}
	// Before the re-publish CI still waits on the fixer's side.
	if want := "waiting: CI red at 11111111: unit; the keeper's CI fixer takes it"; redCompute(f).What != want {
		t.Fatalf("before re-publish: What = %q, want %q", redCompute(f).What, want)
	}
	f.republish(newHead)
	if _, err := f.s.AppendEvent(f.ctx, cistatus.Event, "g1", "g1/a", map[string]any{"sha": newHead, "state": "pending"}); err != nil {
		t.Fatal(err)
	}
	if want := "waiting: CI red at 11111111: unit; re-testing on the new main (33333333) at 22222222"; redCompute(f).What != want {
		t.Fatalf("after re-publish: What = %q, want %q", redCompute(f).What, want)
	}
}

func TestNeedsCIRedOlderHeadRepublishedShowsCIRunning(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	redPublished(f, redHead)
	redCI(f, redHead, "unit")
	f.republish(newHead)
	if want := "waiting: CI running at 22222222"; redCompute(f).What != want {
		t.Fatalf("What = %q, want %q", redCompute(f).What, want)
	}
}
