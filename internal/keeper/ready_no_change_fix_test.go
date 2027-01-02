package keeper

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// rncFixedNothing sends g1/a back for a CI failure and then stands in for a fix attempt that
// changed nothing: the task is verified and approved again at the head it was published from.
func rncFixedNothing(t *testing.T, e *ciFixEnv) string {
	t.Helper()
	ctx := context.Background()
	pub := rsbPass(t, e)
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskVerified)
	n, err := e.o.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.ApproveTask(ctx, taskID, n); err != nil {
		t.Fatal(err)
	}
	return pub
}

func TestReadyAfterNoChangeFixMarksGreenPRReady(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	pub := rncFixedNothing(t, e)

	e.ciFixScript(t, "success")
	res := e.pass(t)
	if len(res.ReadyHooks) != 1 || !res.ReadyHooks[0].OK || res.ReadyHooks[0].HeadSHA != pub {
		t.Fatalf("ready hooks = %+v, want one at %s\n%s", res.ReadyHooks, pub, e.out)
	}
	if evs := fixNothingEvents(t, e, MarkedReadyEvent); len(evs) != 1 || evs[0]["head"] != pub {
		t.Fatalf("marked-ready events = %v, want one at %s", evs, pub)
	}
	tk := ciFixStatus(t, e)
	if tk.Status != store.TaskMergeable || !tk.Approved {
		t.Fatalf("task = %s, approved %v; want mergeable and approved\n%s", tk.Status, tk.Approved, e.out)
	}
	if e.ciFixPublished(t) != pub || len(res.Republished) != 0 || len(e.fake.Calls()) != 0 {
		t.Fatalf("published %s, result %+v; want it left at %s with no agent run", e.ciFixPublished(t), res, pub)
	}
	if want := taskID + ": marked ready for review at " + pub; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
}

func TestReadyAfterNoChangeFixStaysDraftWhileCIRed(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	pub := rncFixedNothing(t, e)

	res := e.pass(t)
	if len(res.ReadyHooks) != 0 || len(fixNothingEvents(t, e, MarkedReadyEvent)) != 0 {
		t.Fatalf("ready hooks = %+v, want none while CI is red\n%s", res.ReadyHooks, e.out)
	}
	// The failure was acted on already: it is not sent back again.
	if evs := fixNothingEvents(t, e, CIFixStartedEvent); len(evs) != 1 {
		t.Fatalf("ci-fix-started events = %v, want the one of the first failure", evs)
	}
	tk := ciFixStatus(t, e)
	if !store.IsPublished(tk.Status) || e.ciFixPublished(t) != pub {
		t.Fatalf("task = %s at %s, want published at %s\n%s", tk.Status, e.ciFixPublished(t), pub, e.out)
	}
}
