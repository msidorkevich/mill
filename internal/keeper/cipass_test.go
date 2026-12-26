package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// ciPass runs CIPass with e's options and fails the test on an error.
func (e *ciFixEnv) ciPass(t *testing.T) Result {
	t.Helper()
	res, err := CIPass(context.Background(), e.o)
	if err != nil {
		t.Fatalf("CIPass: %v\nlog:\n%s", err, e.out)
	}
	return res
}

// ciPassMarkedReady counts the marked-ready events of g1/a at head.
func ciPassMarkedReady(t *testing.T, e *ciFixEnv, head string) int {
	t.Helper()
	n := 0
	for _, d := range fixNothingEvents(t, e, MarkedReadyEvent) {
		if d["head"] == head {
			n++
		}
	}
	return n
}

// ciPassNoMoves fails the test when any restack, publish, gate or combined check event was
// recorded after seq.
func ciPassNoMoves(t *testing.T, e *ciFixEnv, seq int64) {
	t.Helper()
	evs, err := e.o.Store.Events(context.Background(), seq, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		switch {
		case ev.Kind == "task-restacked", ev.Kind == "task-rebased", ev.Kind == "task-published",
			ev.Kind == "task-gate", ev.Kind == "ci-republished", strings.HasPrefix(ev.Kind, "combined-"):
			t.Fatalf("CIPass recorded a %s event for %s: %s\n%s", ev.Kind, ev.TaskID, ev.Data, e.out)
		}
	}
}

// ciPassLastSeq is the sequence number of the last event recorded.
func ciPassLastSeq(t *testing.T, e *ciFixEnv) int64 {
	t.Helper()
	evs, err := e.o.Store.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(evs) == 0 {
		return 0
	}
	return evs[len(evs)-1].Seq
}

func TestCIPassRecordsGreenStatusAndMarksReady(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "success")
	pub := e.ciFixPublished(t)
	seq := ciPassLastSeq(t, e)

	res := e.ciPass(t)
	if len(res.CI) != 1 || res.CI[0].TaskID != taskID || res.CI[0].State != "success" || res.CI[0].SHA != pub {
		t.Fatalf("CI changes = %+v; want success at %s\n%s", res.CI, pub, e.out)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskCIGreen {
		t.Fatalf("status = %s, want ci-green\n%s", tk.Status, e.out)
	}
	if len(res.ReadyHooks) != 1 || !res.ReadyHooks[0].OK || res.ReadyHooks[0].HeadSHA != pub {
		t.Fatalf("ready hooks = %+v; want one at %s\n%s", res.ReadyHooks, pub, e.out)
	}
	if n := ciPassMarkedReady(t, e, pub); n != 1 {
		t.Fatalf("%d marked-ready events at %s, want 1\n%s", n, pub, e.out)
	}
	if len(res.Rebased) != 0 || len(res.Republished) != 0 || len(res.Sync.Republished) != 0 || len(e.fake.Calls()) != 0 {
		t.Fatalf("result = %+v, agent calls %d; want no restack, publish or agent", res, len(e.fake.Calls()))
	}
	ciPassNoMoves(t, e, seq)
}

func TestCIPassQueuesCIFixForRedPR(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	seq := ciPassLastSeq(t, e)

	res := e.ciPass(t)
	if len(res.Queued) != 1 || res.Queued[0].TaskID != taskID || !res.Queued[0].Queued || res.Queued[0].Kind != store.KeeperWorkCIFix ||
		res.Queued[0].Reason != "CI failed at "+pub {
		t.Fatalf("queued = %+v; want the CI fixer of %s at %s\n%s", res.Queued, taskID, pub, e.out)
	}
	if !strings.Contains(e.out.String(), "queued CI fixer for "+taskID+"\n") {
		t.Fatalf("output does not report the queued CI fixer:\n%s", e.out)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskCIRed || tk.SentBack {
		t.Fatalf("task = %s sent back %v; want ci-red, not sent back", tk.Status, tk.SentBack)
	}
	if n := len(e.fake.Calls()); n != 0 || len(res.Fixed) != 0 {
		t.Fatalf("agent calls = %d, fixed = %v; want no fixer in the CI pass", n, res.Fixed)
	}
	if len(res.ReadyHooks) != 0 {
		t.Fatalf("ready hooks = %+v; want none for a red PR", res.ReadyHooks)
	}
	queuedCIFixClaim(t, e.o.Store)
	ciPassNoMoves(t, e, seq)
}

func TestCIPassSkipsTaskClaimedByAnotherStep(t *testing.T) {
	t.Parallel()
	for _, shared := range []bool{false, true} {
		name := "other claimer"
		if shared {
			name = "same claimer as the pass"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			ctx := context.Background()
			e := ciFixSetup(t, "true", runner.Script{}, true)
			e.ciFixScript(t, "success")
			pub := e.ciFixPublished(t)
			// Another step (a restack of a Pass in this process) holds the task's claim.
			holder := store.NewClaimer("keep")
			if err := e.o.Store.ClaimTasks(ctx, holder, []string{taskID}); err != nil {
				t.Fatal(err)
			}
			if err := e.o.Store.SetClaimActivity(ctx, holder, taskID, "keep: restack"); err != nil {
				t.Fatal(err)
			}
			if shared {
				e.o.Claimer = holder
			}

			res := e.ciPass(t)
			if len(res.Busy) != 1 || res.Busy[0].TaskID != taskID {
				t.Fatalf("busy = %+v; want %s busy\n%s", res.Busy, taskID, e.out)
			}
			if n := ciPassMarkedReady(t, e, pub); n != 0 || len(res.ReadyHooks) != 0 {
				t.Fatalf("%d marked-ready events, hooks %+v; want none while the task is claimed\n%s", n, res.ReadyHooks, e.out)
			}
			if !strings.Contains(e.out.String(), "keep: restack); left unchanged") {
				t.Fatalf("output does not report the busy task:\n%s", e.out)
			}

			// Once the other step released the task, a later CIPass marks it ready.
			if err := e.o.Store.ReleaseClaims(ctx, holder, []string{taskID}); err != nil {
				t.Fatal(err)
			}
			e.now = e.now.Add(ciFixInterval)
			res = e.ciPass(t)
			if n := ciPassMarkedReady(t, e, pub); n != 1 || len(res.ReadyHooks) != 1 || len(res.Busy) != 0 {
				t.Fatalf("%d marked-ready events, hooks %+v, busy %+v; want it marked ready once\n%s", n, res.ReadyHooks, res.Busy, e.out)
			}
		})
	}
}
