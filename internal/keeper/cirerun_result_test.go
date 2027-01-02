package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// rerunDone makes the first run fail in TestFlaky and runs the pass that re-runs it.
func rerunDone(t *testing.T) (*rerunEnv, string) {
	t.Helper()
	e := rerunSetup(t)
	e.ciFixScript(t, "failure", failing("TestFlaky", "example.test/m/other"))
	pub := e.ciFixPublished(t)
	e.pass(t)
	if e.reruns(t) != 1 {
		t.Fatalf("reruns = %d, want 1\n%s", e.reruns(t), e.out)
	}
	return e, pub
}

// nextPass moves the clock past the status interval and runs a pass.
func (e *rerunEnv) nextPass(t *testing.T) {
	t.Helper()
	e.now = e.now.Add(2 * ciFixInterval)
	e.pass(t)
}

func TestCIRerunResultGreenRecordsFlakyAndDraftsFixGoal(t *testing.T) {
	t.Parallel()
	e, pub := rerunDone(t)
	e.ciFixScript(t, "success")
	e.nextPass(t)

	evs := cbmEvents(t, e.ciFixEnv, taskID, "ci-flaky")
	if len(evs) != 1 || evs[0]["sha"] != pub || strings.Join(strs(evs[0]["tests"]), ",") != "TestFlaky" {
		t.Fatalf("ci-flaky events = %v; want one for TestFlaky at %s\n%s", evs, pub, e.out)
	}
	if want := taskID + ": CI passed on the re-run at " + short(pub) + "; TestFlaky recorded as flaky"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	goals, err := e.o.Store.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	fixes := 0
	for _, g := range goals {
		if strings.Contains(g.Title, "TestFlaky") {
			fixes++
		}
	}
	if fixes != 1 {
		t.Fatalf("goals = %+v; want one flaky-fix goal for TestFlaky", goals)
	}
	if st := ciFixStatus(t, e.ciFixEnv); st.Status != store.TaskMergeable {
		t.Fatalf("status = %s, want %s", st.Status, store.TaskMergeable)
	}

	// Later passes record and propose nothing more.
	e.nextPass(t)
	if evs := cbmEvents(t, e.ciFixEnv, taskID, "ci-flaky"); len(evs) != 1 {
		t.Fatalf("ci-flaky events = %v; want one", evs)
	}
	if after, _ := e.o.Store.ListGoals(context.Background()); len(after) != len(goals) {
		t.Fatalf("goals went from %d to %d", len(goals), len(after))
	}
}

func TestCIRerunResultRedAtSameHeadBlocksWithBothFailuresAndQueuesNoFixer(t *testing.T) {
	t.Parallel()
	e, pub := rerunDone(t)
	// The re-run is pending, then fails: a new result at the same head.
	e.ciFixScript(t, "pending")
	e.nextPass(t)
	// The re-run fails in a test the change reaches.
	e.ciFixScript(t, "failure", failing("TestMine", "example.test/m"))
	e.nextPass(t)

	st := ciFixStatus(t, e.ciFixEnv)
	want := "CI failed twice at " + short(pub) + ": first run: TestFlaky; re-run: TestMine; it clears by itself once CI at " + short(pub) + " passes (re-run it), or send it back with mill review changes " + taskID
	if st.Status != store.TaskBlocked || st.Reason != want {
		t.Fatalf("status = %s, reason = %q; want blocked with %q\n%s", st.Status, st.Reason, want, e.out)
	}
	if st.BlockClear == nil || *st.BlockClear != (store.BlockClear{Kind: store.ClearCIGreen, Ref: pub}) {
		t.Fatalf("block clear = %+v; want ci-green at %s", st.BlockClear, pub)
	}
	if q := e.queued(t); q != 0 {
		t.Fatalf("queued fixers = %d, want 0", q)
	}
	if evs := cbmEvents(t, e.ciFixEnv, taskID, "ci-flaky"); len(evs) != 0 {
		t.Fatalf("ci-flaky events = %v; want none", evs)
	}
}

func TestCIRerunResultOfOlderHeadIsIgnoredForNewFailure(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	// A re-run of an older head, which the current head has replaced.
	if _, err := e.o.Store.AppendEvent(context.Background(), CIRerunEvent, "g1", taskID, map[string]any{"seq": 1, "sha": "0123456789abcdef", "failed": []string{"TestOld"}}); err != nil {
		t.Fatal(err)
	}
	e.ciFixScript(t, "failure", failing("TestMine", "example.test/m"))
	e.pass(t)
	if st := ciFixStatus(t, e.ciFixEnv); st.Status == store.TaskBlocked {
		t.Fatalf("task blocked (%q) by the re-run of an older head", st.Reason)
	}
	if q := e.queued(t); q != 1 {
		t.Fatalf("queued fixers = %d, want 1 for the fresh failure\n%s", q, e.out)
	}
}
