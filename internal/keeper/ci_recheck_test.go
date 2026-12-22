package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// crRecordedRed approves g1/a and records a CI failure of it with ci_fix off, so that the task
// is ci-red and approved, then turns ci_fix on. It returns the published head.
func crRecordedRed(t *testing.T, e *ciFixEnv) string {
	t.Helper()
	ctx := context.Background()
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskVerified)
	n, err := e.o.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.ApproveTask(ctx, taskID, n); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskPublished)
	e.o.Cfg.CIFix = false
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	e.pass(t)
	if tk := ciFixStatus(t, e); tk.Status != store.TaskCIRed {
		t.Fatalf("status = %s (%s), want ci-red\n%s", tk.Status, tk.Reason, e.out)
	}
	if !ciFixStatus(t, e).Approved {
		t.Fatalf("published task is not approved\n%s", e.out)
	}
	e.o.Cfg.CIFix = true
	return pub
}

// crWantStoodDown fails unless the pass with result res read CI at pub again and left g1/a
// alone: no send-back, no queued fixer, its approval kept.
func crWantStoodDown(t *testing.T, e *ciFixEnv, res Result, pub, status string, approvedAttempt int) {
	t.Helper()
	// The pass's poll was not due (the clock did not move): the second query is the re-read.
	if q := e.ciFixQueried(t); len(q) != 2 || q[1] != pub {
		t.Fatalf("status hook queried %v, want %s twice\n%s", q, pub, e.out)
	}
	if len(e.fake.Calls()) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 || len(res.Queued) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want no CI fix\n%s", len(e.fake.Calls()), res, e.out)
	}
	if evs := fixNothingEvents(t, e, CIFixStartedEvent); len(evs) != 0 {
		t.Fatalf("ci-fix-started events = %v, want none", evs)
	}
	tk := ciFixStatus(t, e)
	if tk.Status != status || tk.SentBack || !tk.Approved || tk.ApprovedAttempt != approvedAttempt {
		t.Fatalf("task = %s, sent back %v, approved %v at %d; want %s with its approval at %d kept\n%s",
			tk.Status, tk.SentBack, tk.Approved, tk.ApprovedAttempt, status, approvedAttempt, e.out)
	}
	if want := taskID + ": CI passed since; no fix needed\n"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	if rec := staleBaseLatest(t, e); rec.SHA != pub {
		t.Fatalf("latest CI record is of %s, want %s", rec.SHA, pub)
	}
}

func TestCIRecheckSuccessSinceRunsNoFixAndKeepsApproval(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	pub := crRecordedRed(t, e)
	approved := ciFixStatus(t, e).ApprovedAttempt

	e.ciFixScript(t, "success")
	res := e.pass(t)
	crWantStoodDown(t, e, res, pub, store.TaskCIGreen, approved)
	if rec := staleBaseLatest(t, e); rec.State != "success" {
		t.Fatalf("latest CI record = %s, want success recorded", rec.State)
	}
}

func TestCIRecheckPendingSinceRunsNoFix(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	pub := crRecordedRed(t, e)
	approved := ciFixStatus(t, e).ApprovedAttempt

	e.ciFixScript(t, "pending")
	res := e.pass(t)
	// A pending state is recorded but sets no status: the task keeps the one it had.
	crWantStoodDown(t, e, res, pub, store.TaskCIRed, approved)
	if rec := staleBaseLatest(t, e); rec.State != "pending" {
		t.Fatalf("latest CI record = %s, want pending recorded", rec.State)
	}
}

func TestCIRecheckSuccessSinceQueuesNoFixer(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	pub := crRecordedRed(t, e)
	approved := ciFixStatus(t, e).ApprovedAttempt
	e.o.QueueWork = true

	e.ciFixScript(t, "success")
	res := e.pass(t)
	crWantStoodDown(t, e, res, pub, store.TaskCIGreen, approved)
	q, err := e.o.Store.KeeperWorkQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(q) != 0 {
		t.Fatalf("keeper work = %+v, want none queued", q)
	}
}

func TestCIRecheckStillFailingStartsFix(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	pub := crRecordedRed(t, e)

	res := e.pass(t)
	if q := e.ciFixQueried(t); len(q) != 2 || q[1] != pub {
		t.Fatalf("status hook queried %v, want %s twice\n%s", q, pub, e.out)
	}
	rsbWantSentBack(t, e, res, pub)
	if strings.Contains(e.out.String(), "no fix needed") {
		t.Fatalf("output says no fix was needed:\n%s", e.out)
	}
}
