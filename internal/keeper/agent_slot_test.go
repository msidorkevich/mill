package keeper

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// kslotGate counts the slots a pass asks for and releases, and the agent calls made before
// each slot was granted.
type kslotGate struct {
	mu       sync.Mutex
	free     bool
	asked    []string
	released int
	before   []int // fake-runner calls at the moment each slot was asked for
}

// kslotInstall makes e's pass ask g for agent slots.
func kslotInstall(e *env, g *kslotGate) {
	e.o.TryAgent = func(id string) (func(), bool) {
		g.mu.Lock()
		defer g.mu.Unlock()
		g.asked = append(g.asked, id)
		g.before = append(g.before, len(e.fake.Calls()))
		if !g.free {
			return nil, false
		}
		return func() {
			g.mu.Lock()
			defer g.mu.Unlock()
			g.released++
		}, true
	}
}

// kslotSkippedForSlot reports whether res lists taskID as skipped for want of an agent slot.
func kslotSkippedForSlot(res Result) bool {
	for _, sk := range res.Skipped {
		if sk.TaskID == taskID && strings.Contains(sk.Reason, "max_parallel") {
			return true
		}
	}
	return false
}

func TestPassRunsGateFixerOnlyWithAgentSlotAndReleasesItOnce(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q fixed shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": resolved + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	g := &kslotGate{free: true}
	kslotInstall(e, g)
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)

	res := e.pass(t)
	if len(res.Fixed) != 1 || res.Fixed[0] != taskID || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if len(g.asked) != 1 || g.asked[0] != taskID || g.before[0] != 0 {
		t.Fatalf("slots asked for %v with %v agent calls made before; want one for %s before any agent", g.asked, g.before, taskID)
	}
	if g.released != 1 {
		t.Fatalf("slot released %d times, want 1", g.released)
	}
}

func TestPassSkipsGateFixerWhenNoAgentSlot(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q fixed shared.txt", runner.Script{})
	g := &kslotGate{}
	kslotInstall(e, g)
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)
	ctx := context.Background()
	before, err := e.o.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}

	res := e.pass(t)
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none\n%s", n, e.out)
	}
	if !kslotSkippedForSlot(res) || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v; want %s skipped for max_parallel\n%s", res, taskID, e.out)
	}
	tk, err := e.o.Store.GetTask(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != before.Status {
		t.Fatalf("status = %s (%s), want %s", tk.Status, tk.Reason, before.Status)
	}
	// The fixer committed nothing: the branch is at the head the restack left.
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Rebased) != 1 || br.HeadSHA != res.Rebased[0].NewHead || git(t, e.wt, "rev-parse", "HEAD") != br.HeadSHA {
		t.Fatalf("branch = %+v, rebased %+v; want the restacked head unchanged by a fixer", br, res.Rebased)
	}
}

func TestPassRunsCIFixerOnlyWithAgentSlotAndReleasesItOnce(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	g := &kslotGate{free: true}
	kslotInstall(e.env, g)
	e.ciFixScript(t, "failure", ciFixChecks...)

	res := e.pass(t)
	if len(res.Fixed) != 1 || res.Fixed[0] != taskID || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if len(g.asked) != 1 || g.asked[0] != taskID || g.before[0] != 0 {
		t.Fatalf("slots asked for %v with %v agent calls made before; want one for %s before any agent", g.asked, g.before, taskID)
	}
	if g.released != 1 {
		t.Fatalf("slot released %d times, want 1", g.released)
	}
}

func TestPassSkipsCIFixerWhenNoAgentSlot(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	g := &kslotGate{}
	kslotInstall(e.env, g)
	e.ciFixScript(t, "failure", ciFixChecks...)
	ctx := context.Background()
	before, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}

	res := e.pass(t)
	if n := len(e.fake.Calls()); n != 0 {
		t.Fatalf("agent calls = %d, want none\n%s", n, e.out)
	}
	if !kslotSkippedForSlot(res) || len(res.Fixed) != 0 || len(res.Blocked) != 0 || len(res.Republished) != 0 {
		t.Fatalf("result = %+v; want %s skipped for max_parallel\n%s", res, taskID, e.out)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
	after, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	if after.HeadSHA != before.HeadSHA || after.PublishedSHA != before.PublishedSHA || after.GateSHA != before.GateSHA {
		t.Fatalf("branch = %+v, was %+v", after, before)
	}
	evs, err := e.o.Store.TaskEvents(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	for _, ev := range evs {
		if ev.Kind == CIFixStartedEvent {
			t.Fatalf("%s recorded without an agent slot", CIFixStartedEvent)
		}
	}
}
