package keeper

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// ccrCheck is a check that stands for a cancelled CI run.
func ccrCheck() hook.StatusCheck {
	return hook.StatusCheck{Name: "ci", State: "pending", URL: "https://ci.example/run", Summary: "cancelled", Cancelled: hook.CancelledRun}
}

// ccrGreen is the successful run.
func ccrGreen() hook.StatusCheck {
	return hook.StatusCheck{Name: "ci", State: "success", URL: "https://ci.example/run", Summary: "ok"}
}

// ccrReruns are the reasons of the ci-rerun events of g1/a.
func ccrReruns(t *testing.T, e *rerunEnv) []string {
	t.Helper()
	var out []string
	for _, d := range cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent) {
		reason, _ := d["reason"].(string)
		out = append(out, reason)
	}
	return out
}

// ccrRerun is a published task whose cancelled run was re-run once.
func ccrRerun(t *testing.T) (*rerunEnv, string) {
	t.Helper()
	e := rerunSetup(t)
	e.ciFixScript(t, "pending", ccrCheck())
	e.pass(t)
	if got := ccrReruns(t, e); len(got) != 1 || got[0] != store.CIRerunReasonCancelled || e.reruns(t) != 1 {
		t.Fatalf("ci-rerun reasons = %v, reruns sent = %d; want one cancelled re-run\n%s", got, e.reruns(t), e.out)
	}
	return e, e.ciFixPublished(t)
}

func TestCancelledRunIsRerunOncePerHead(t *testing.T) {
	t.Parallel()
	e, pub := ccrRerun(t)
	e.pass(t)
	e.nextPass(t)
	if n := e.reruns(t); n != 1 {
		t.Fatalf("reruns sent = %d, want 1\n%s", n, e.out)
	}
	evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent)
	if len(evs) != 1 || evs[0]["sha"] != pub || evs[0]["reason"] != store.CIRerunReasonCancelled || strings.Join(strs(evs[0]["failed"]), ",") != "ci" {
		t.Fatalf("ci-rerun events = %v; want one cancelled re-run of ci at %s", evs, pub)
	}
	cnrQuiet(t, e)
}

func TestCancelledRunIsNotRerunWhileAnotherCheckIsPendingOrOnFailure(t *testing.T) {
	t.Parallel()
	queued := hook.StatusCheck{Name: "lint", State: "pending", URL: "https://ci.example/lint", Summary: "queued"}
	for _, tc := range []struct {
		name, state string
		checks      []hook.StatusCheck
	}{
		{"pending check without the mark", "pending", []hook.StatusCheck{ccrCheck(), queued}},
		{"failure", "failure", []hook.StatusCheck{ccrCheck(), failing("TestMine", "example.test/m")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e := rerunSetup(t)
			e.ciFixScript(t, tc.state, tc.checks...)
			e.pass(t)
			e.nextPass(t)
			for _, r := range ccrReruns(t, e) {
				if r == store.CIRerunReasonCancelled {
					t.Fatalf("a cancelled re-run was recorded\n%s", e.out)
				}
			}
			if n := e.reruns(t); n != 0 {
				t.Fatalf("reruns sent = %d, want none\n%s", n, e.out)
			}
		})
	}
}

func TestCancelledRunOfOlderHeadIsNotRerun(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	// The status hook fails to report CI, so the record of the older head stays the latest.
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"status"'*) exit 3;; esac; printf '%s' "$in" | ` + e.o.Cfg.Status
	cnrRecord(t, e, "0123456789abcdef0123456789abcdef01234567", ccrCheck())
	e.pass(t)
	if got := ccrReruns(t, e); len(got) != 0 || e.reruns(t) != 0 {
		t.Fatalf("ci-rerun reasons = %v, reruns = %d; want none\n%s", got, e.reruns(t), e.out)
	}
}

func TestCancelledRunHoldsReadyUntilLaterSuccess(t *testing.T) {
	t.Parallel()
	e, pub := ccrRerun(t)
	e.nextPass(t)
	if evs := cbmEvents(t, e.ciFixEnv, taskID, MarkedReadyEvent); len(evs) != 0 {
		t.Fatalf("marked-ready events = %v; want none while the run is cancelled\n%s", evs, e.out)
	}
	e.ciFixScript(t, "success", ccrGreen())
	e.nextPass(t)
	if evs := cbmEvents(t, e.ciFixEnv, taskID, MarkedReadyEvent); len(evs) != 1 || evs[0]["head"] != pub {
		t.Fatalf("marked-ready events = %v; want one for %s\n%s", evs, pub, e.out)
	}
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

func TestCancelledRunAgainIsLoggedOnceAndNotRerun(t *testing.T) {
	t.Parallel()
	e, pub := ccrRerun(t)
	cnrRecord(t, e, pub, ccrCheck())
	e.pass(t)
	e.pass(t)
	if got := ccrReruns(t, e); len(got) != 1 || e.reruns(t) != 1 {
		t.Fatalf("ci-rerun reasons = %v, reruns = %d; want the first only\n%s", got, e.reruns(t), e.out)
	}
	if n := strings.Count(e.out.String(), "was cancelled again"); n != 1 {
		t.Fatalf("the second cancellation is logged %d times, want once:\n%s", n, e.out)
	}
	cnrQuiet(t, e)
}

func TestCancelledRunRerunThenFailureIsFirstFailure(t *testing.T) {
	t.Parallel()
	e, _ := ccrRerun(t)
	e.ciFixScript(t, "failure", failing("TestFlaky", "example.test/m/other"))
	e.nextPass(t)
	got := ccrReruns(t, e)
	if len(got) != 2 || got[1] != store.CIRerunReasonUnreachable {
		t.Fatalf("ci-rerun reasons = %v; want cancelled then unreachable\n%s", got, e.out)
	}
	if st := ciFixStatus(t, e.ciFixEnv).Status; st == store.TaskBlocked {
		t.Fatalf("task is blocked; a failure after a cancelled re-run is a first failure\n%s", e.out)
	}
}

func TestCancelledRunRerunHookFailureIsRetried(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "pending", ccrCheck())
	if err := os.WriteFile(e.fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.pass(t)
	if got := ccrReruns(t, e); len(got) != 0 {
		t.Fatalf("ci-rerun reasons = %v; want none after a failed hook\n%s", got, e.out)
	}
	if err := os.Remove(e.fail); err != nil {
		t.Fatal(err)
	}
	e.pass(t)
	if got := ccrReruns(t, e); len(got) != 1 || e.reruns(t) != 1 {
		t.Fatalf("ci-rerun reasons = %v, reruns = %d; want one\n%s", got, e.reruns(t), e.out)
	}
}
