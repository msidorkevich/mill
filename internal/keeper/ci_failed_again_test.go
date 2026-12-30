package keeper

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// ciAgainRerun approves g1/a (published), makes its first CI run fail in the unreachable TestFlaky, runs the
// pass that re-runs it, then makes the re-run fail with checks at the same head. It returns the env, the published head and the attempts before the re-run failed.
func ciAgainRerun(t *testing.T, checks ...hook.StatusCheck) (*rerunEnv, string, int) {
	t.Helper()
	ctx := context.Background()
	e := rerunSetup(t)
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskVerified)
	n, err := e.o.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.ApproveTask(ctx, taskID, n); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskPublished)
	e.ciFixScript(t, "failure", failing("TestFlaky", "example.test/m/other"))
	pub := e.ciFixPublished(t)
	e.pass(t)
	if e.reruns(t) != 1 {
		t.Fatalf("reruns = %d, want 1\n%s", e.reruns(t), e.out)
	}
	// The re-run is pending, then fails: a new result at the same head.
	e.ciFixScript(t, "pending")
	e.nextPass(t)
	e.ciFixScript(t, "failure", checks...)
	e.nextPass(t)
	return e, pub, n
}

// ciAgainFixGoals returns the goals whose title names test.
func ciAgainFixGoals(t *testing.T, e *rerunEnv, test string) []store.Goal {
	t.Helper()
	goals, err := e.o.Store.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Goal
	for _, g := range goals {
		if strings.Contains(g.Title, test) {
			out = append(out, g)
		}
	}
	return out
}

func TestCIAgainUnreachableFailureHoldsTaskOnFlakyPath(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, pub, n := ciAgainRerun(t, failing("TestOther", "example.test/m/other"))

	fixes := ciAgainFixGoals(t, e, "TestOther")
	// The env lets mill approve the goal it drafts.
	if len(fixes) != 1 || store.GoalClosed(fixes[0].Status) {
		t.Fatalf("%d fix goals for TestOther; want one open\n%s", len(fixes), e.out)
	}
	if !strings.Contains(e.out.String(), taskID+": drafted goal "+fixes[0].ID+" to fix the flaky tests") {
		t.Fatalf("output does not report drafting %s:\n%s", fixes[0].ID, e.out)
	}
	goal := fixes[0].ID
	tk := ciFixStatus(t, e.ciFixEnv)
	want := "CI failed again at " + short(pub) + " on TestOther, which " + taskID + "'s change cannot reach: the failure is not caused by this task; held until fix goal " + goal + " lands (mill goal show " + goal + ")"
	if tk.Status != store.TaskBlocked || tk.Reason != want || tk.RestackBlockedFrom == "" {
		t.Fatalf("status = %s (restack from %q), reason = %q; want held with %q\n%s", tk.Status, tk.RestackBlockedFrom, tk.Reason, want, e.out)
	}
	if !tk.Approved || tk.ApprovedAttempt != n {
		t.Fatalf("approved = %v (attempt %d); want the approval of attempt %d kept", tk.Approved, tk.ApprovedAttempt, n)
	}
	if m, err := e.o.Store.MaxAttemptN(ctx, taskID); err != nil || m != n {
		t.Fatalf("attempts = %d (%v); want still %d", m, err, n)
	}
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if br.FlakySHA != pub {
		t.Fatalf("flaky head = %q, want %s", br.FlakySHA, pub)
	}
	evs, err := e.o.Store.TaskEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	var held []store.GateFlakyBlockedData
	for _, ev := range evs {
		if ev.Kind != "gate-flaky-blocked" {
			continue
		}
		var d store.GateFlakyBlockedData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		held = append(held, d)
	}
	if len(held) != 1 || held[0].Phase != "ci" || held[0].Head != pub ||
		strings.Join(held[0].Commands, ",") != "CI" || strings.Join(held[0].Tests["CI"], ",") != "TestOther" ||
		strings.Join(held[0].Goals, ",") != goal {
		t.Fatalf("gate-flaky-blocked events = %+v; want one in phase ci at %s for TestOther fixed by %s", held, pub, goal)
	}
	if q := e.queued(t); q != 0 {
		t.Fatalf("queued fixers = %d, want 0", q)
	}
}

func TestCIAgainReachableFailureBlocksTask(t *testing.T) {
	t.Parallel()
	e, pub, _ := ciAgainRerun(t, failing("TestMine", "example.test/m"))
	tk := ciFixStatus(t, e.ciFixEnv)
	want := "CI failed twice at " + short(pub) + ": first run: TestFlaky; re-run: TestMine; it clears by itself once CI at " + short(pub) + " passes (re-run it), or send it back with mill review changes " + taskID
	if tk.Status != store.TaskBlocked || tk.Reason != want || tk.RestackBlockedFrom != "" {
		t.Fatalf("status = %s (restack from %q), reason = %q; want blocked with %q\n%s", tk.Status, tk.RestackBlockedFrom, tk.Reason, want, e.out)
	}
	if tk.BlockClear == nil || *tk.BlockClear != (store.BlockClear{Kind: store.ClearCIGreen, Ref: pub}) {
		t.Fatalf("block clear = %+v; want ci-green at %s", tk.BlockClear, pub)
	}
	if fixes := ciAgainFixGoals(t, e, "TestMine"); len(fixes) != 0 {
		t.Fatalf("%d fix goals for TestMine; want none", len(fixes))
	}
}
