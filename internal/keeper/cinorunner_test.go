package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// cnrCheck is a check whose job was cancelled before it got a runner.
func cnrCheck() hook.StatusCheck {
	return hook.StatusCheck{Name: "unit", State: "pending", URL: "https://ci.example/unit", Summary: "cancelled", Cancelled: hook.CancelledNoRunner}
}

// cnrRecord appends a pending ci-status record of sha with checks, as a later CI poll would.
func cnrRecord(t *testing.T, e *rerunEnv, sha string, checks ...hook.StatusCheck) {
	t.Helper()
	d := map[string]any{"sha": sha, "state": "pending", "url": "https://example.test/pr/1", "checks": checks, "mergeable": "unknown"}
	if _, err := e.o.Store.AppendEvent(context.Background(), cistatus.Event, "g1", taskID, d); err != nil {
		t.Fatal(err)
	}
}

// cnrEvents are the no-runner ci-rerun events of g1/a.
func cnrEvents(t *testing.T, e *rerunEnv) []map[string]any {
	t.Helper()
	var out []map[string]any
	for _, d := range cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent) {
		if d["reason"] == store.CIRerunReasonNoRunner {
			out = append(out, d)
		}
	}
	return out
}

func cnrQuiet(t *testing.T, e *rerunEnv) {
	t.Helper()
	if n := len(e.fake.Calls()); n != 0 || e.queued(t) != 0 {
		t.Fatalf("agent calls = %d, queued fixers = %d; want none\n%s", n, e.queued(t), e.out)
	}
	if st := ciFixStatus(t, e.ciFixEnv).Status; st != store.TaskPublished {
		t.Fatalf("task status = %s, want %s", st, store.TaskPublished)
	}
}

func TestCINoRunnerRerunsOncePerRecord(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "pending", cnrCheck())
	pub := e.ciFixPublished(t)
	e.pass(t)
	e.pass(t)
	if n := e.reruns(t); n != 1 {
		t.Fatalf("reruns sent = %d, want 1\n%s", n, e.out)
	}
	evs := cnrEvents(t, e)
	if len(evs) != 1 || evs[0]["sha"] != pub || strings.Join(strs(evs[0]["failed"]), ",") != "unit" {
		t.Fatalf("no-runner ci-rerun events = %v; want one for unit at %s", evs, pub)
	}
	cnrQuiet(t, e)
}

func TestCINoRunnerRerunsAtMostThreeTimesPerHead(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "pending", cnrCheck())
	e.pass(t)
	pub := e.ciFixPublished(t)
	for range 5 {
		cnrRecord(t, e, pub, cnrCheck())
		e.pass(t)
	}
	if n, evs := e.reruns(t), cnrEvents(t, e); n != 3 || len(evs) != 3 {
		t.Fatalf("reruns = %d, events = %d; want 3 and 3\n%s", n, len(evs), e.out)
	}
	if got := strings.Count(e.out.String(), "not re-running them again"); got != 1 {
		t.Fatalf("the note that the limit was reached is logged %d times, want once:\n%s", got, e.out)
	}
	cnrQuiet(t, e)
}

func TestCINoRunnerCountStartsAgainAtNewHead(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	for i := range 3 {
		if _, err := e.o.Store.AppendEvent(context.Background(), CIRerunEvent, "g1", taskID,
			store.CIRerunData{Seq: int64(i + 1), SHA: "0123456789abcdef", Failed: []string{"unit"}, Reason: store.CIRerunReasonNoRunner}); err != nil {
			t.Fatal(err)
		}
	}
	e.ciFixScript(t, "pending", cnrCheck())
	pub := e.ciFixPublished(t)
	e.pass(t)
	evs := cnrEvents(t, e)
	if e.reruns(t) != 1 || len(evs) != 4 || evs[3]["sha"] != pub {
		t.Fatalf("reruns = %d, events = %v; want a re-run at the new head %s", e.reruns(t), evs, pub)
	}
}

func TestCINoRunnerOnOlderHeadCausesNoRerun(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	// The status hook fails to report CI, so the pass records nothing and the record of the
	// older head stays the latest; the rerun event still reaches the hook.
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"status"'*) exit 3;; esac; printf '%s' "$in" | ` + e.o.Cfg.Status
	old := "0123456789abcdef0123456789abcdef01234567"
	cnrRecord(t, e, old, cnrCheck())
	e.pass(t)
	rec, found, err := cistatus.Latest(context.Background(), e.o.Store, taskID)
	if err != nil || !found || rec.SHA != old {
		t.Fatalf("latest CI record = %+v, found %v, err %v; want the record of the older head %s\n%s", rec, found, err, old, e.out)
	}
	if n, evs := e.reruns(t), cnrEvents(t, e); n != 0 || len(evs) != 0 {
		t.Fatalf("reruns = %d, events = %v; want none for a superseded head\n%s", n, evs, e.out)
	}
	cnrQuiet(t, e)
}

func TestCINoRunnerRerunThenGreenRecordsNoFlaky(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "pending", cnrCheck())
	e.pass(t)
	if len(cnrEvents(t, e)) != 1 {
		t.Fatalf("want one no-runner re-run\n%s", e.out)
	}
	e.ciFixScript(t, "success", hook.StatusCheck{Name: "unit", State: "success", URL: "https://ci.example/unit", Summary: "ok"})
	e.now = e.now.Add(ciFixInterval)
	e.pass(t)
	if evs := cbmEvents(t, e.ciFixEnv, taskID, "ci-flaky"); len(evs) != 0 {
		t.Fatalf("ci-flaky events = %v; want none\n%s", evs, e.out)
	}
	goals, err := e.o.Store.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(goals) != 1 {
		t.Fatalf("goals = %d, want only the original (no flaky goal drafted)", len(goals))
	}
}

func TestCINoRunnerRerunThenFailureIsFirstFailure(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "pending", cnrCheck())
	e.pass(t)
	e.ciFixScript(t, "failure", failing("TestFlaky", "example.test/m/other"))
	e.now = e.now.Add(ciFixInterval)
	e.pass(t)
	var reasons []any
	for _, d := range cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent) {
		reasons = append(reasons, d["reason"])
	}
	if len(reasons) != 2 || reasons[1] != store.CIRerunReasonUnreachable {
		t.Fatalf("ci-rerun reasons = %v; want no-runner then unreachable (handled as a first failure)\n%s", reasons, e.out)
	}
	if st := ciFixStatus(t, e.ciFixEnv).Status; st == store.TaskBlocked {
		t.Fatalf("task is blocked; a failure after a no-runner re-run is a first failure\n%s", e.out)
	}
}

// nrpQueued is a check that waits for a runner.
func nrpQueued() hook.StatusCheck {
	return hook.StatusCheck{Name: "unit", State: "pending", URL: "https://ci.example/unit", Summary: "queued"}
}

func TestNoRunnerRerunFiresWhenOverallStateStaysPending(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	pub := e.ciFixPublished(t)
	e.ciFixScript(t, "pending", nrpQueued())
	e.pass(t)
	if n, evs := e.reruns(t), cnrEvents(t, e); n != 0 || len(evs) != 0 {
		t.Fatalf("reruns = %d, events = %v; want none while the check is queued\n%s", n, evs, e.out)
	}
	e.ciFixScript(t, "pending", cnrCheck())
	e.nextPass(t)
	evs := cnrEvents(t, e)
	if len(evs) != 1 || evs[0]["sha"] != pub || strings.Join(strs(evs[0]["failed"]), ",") != "unit" {
		t.Fatalf("no-runner ci-rerun events = %v; want one for unit at %s\n%s", evs, pub, e.out)
	}
	if n := e.reruns(t); n != 1 {
		t.Fatalf("reruns sent = %d, want 1\n%s", n, e.out)
	}
}

func TestIdenticalQueuedStatusStoresOneRecordAndNoRerun(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "pending", nrpQueued())
	e.pass(t)
	e.nextPass(t)
	if n := len(cbmEvents(t, e.ciFixEnv, taskID, cistatus.Event)); n != 1 {
		t.Fatalf("ci-status events = %d, want 1\n%s", n, e.out)
	}
	if n, evs := e.reruns(t), cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent); n != 0 || len(evs) != 0 {
		t.Fatalf("reruns = %d, ci-rerun events = %v; want none\n%s", n, evs, e.out)
	}
}
