package keeper

import (
	"context"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// originPoll is the gate slot polling interval of these tests.
const originPoll = time.Millisecond

// originKeeperAttempts returns role -> origin for every attempt of g1/a the keeper started,
// leaving out the seeded attempt 1. It fails when a role has attempts of different origins.
func originKeeperAttempts(t *testing.T, e *env) map[string]string {
	t.Helper()
	atts, err := e.o.Store.Attempts(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, a := range atts {
		if a.N == 1 {
			if a.Origin != store.OriginRun {
				t.Fatalf("seeded attempt = %+v, want origin %s", a, store.OriginRun)
			}
			continue
		}
		if o, ok := got[a.Role]; ok && o != a.Origin {
			t.Fatalf("attempts = %+v: %s attempts have origins %s and %s", atts, a.Role, o, a.Origin)
		}
		got[a.Role] = a.Origin
	}
	return got
}

// originWant checks the keeper's attempts have exactly the roles of want with their origins.
func originWant(t *testing.T, e *env, want map[string]string) {
	t.Helper()
	got := originKeeperAttempts(t, e)
	if len(got) != len(want) {
		t.Fatalf("attempt origins = %v, want %v\n%s", got, want, e.out)
	}
	for role, o := range want {
		if got[role] != o {
			t.Fatalf("attempt origins = %v, want %v\n%s", got, want, e.out)
		}
	}
}

func TestOriginKeeperCIFixRecordsKeepCIFix(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	e.o.GateSlotPoll = originPoll
	e.ciFixScript(t, "failure", ciFixChecks...)

	if res := e.pass(t); len(res.Fixed) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	originWant(t, e.env, map[string]string{"implementer": store.OriginKeepCIFix, "verifier": store.OriginKeepCIFix})
}

func TestOriginKeeperRestackFixerRecordsKeepFix(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q fixed shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": resolved + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	})
	e.o.GateSlotPoll = originPoll
	tip := e.moveMain(t, "shared.txt", mainSide)
	e.recordResolution(t, tip)

	if res := e.pass(t); len(res.Fixed) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	originWant(t, e, map[string]string{"implementer": store.OriginKeepFix, "verifier": store.OriginKeepFix})
}

func TestOriginKeeperResolutionRecordsKeepResolveOnResolverAndVerifier(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q 'main task' shared.txt", runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	})
	e.o.GateSlotPoll = originPoll
	e.moveMain(t, "shared.txt", mainSide)

	if res := e.pass(t); len(res.ResolvedAgent) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	originWant(t, e, map[string]string{"resolver": store.OriginKeepResolve, "verifier": store.OriginKeepResolve})
}
