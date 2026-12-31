package keeper

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// rpcArgs are the arguments of a `mill run g81` process.
var rpcArgs = []string{"/x/mill", "run", "g81"}

// rpcStore opens the store at path with a process lookup that reports this test process as
// `/x/mill run g81`, so claims are checked for liveness as inside `mill run g81`.
func rpcStore(t *testing.T, path string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), path, store.Options{
		ProcessCommands: func(pids []int) (map[int]string, error) {
			cmds := map[int]string{}
			for _, pid := range pids {
				if pid == os.Getpid() {
					cmds[pid] = "/x/mill run g81"
				}
			}
			return cmds, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func TestRunProcessClaimTakenDuringCombinedGateDefersTheCheck(t *testing.T) {
	t.Parallel()
	l := newClaimActivityLatch(t)
	e := combinedSetup(t, l.script(), []string{"a", "b"}, nil)
	e.o.Store = rpcStore(t, e.o.Paths.DB)
	e.o.Claimer = store.NewClaimerFor("keep", rpcArgs)
	type result struct {
		res CombinedResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := Combined(context.Background(), e.o)
		done <- result{res, err}
	}()

	// While the probe's gate runs the combined check holds no claim, so `mill run g81` can
	// claim a ready branch; the check then finds it busy when it acts on the verdict.
	l.wait(t)
	ctx := context.Background()
	observer := rpcStore(t, e.o.Paths.DB)
	claims, claimsErr := observer.ClaimedTasks(ctx)
	other := store.NewClaimerFor("run", rpcArgs)
	claimErr := observer.ClaimTasks(ctx, other, []string{e.ids[0]})
	l.open(t)
	r := <-done
	if claimsErr != nil {
		t.Fatalf("ClaimedTasks: %v", claimsErr)
	}
	if len(claims) != 0 {
		t.Fatalf("claims while the combined check's gate runs = %+v, want none", claims)
	}
	if claimErr != nil {
		t.Fatalf("ClaimTasks(%s) by another claimer during the gate = %v, want it free", e.ids[0], claimErr)
	}
	if r.err != nil || r.res.Passed || !strings.Contains(r.res.Deferred, e.ids[0]+" is busy") {
		t.Fatalf("Combined = %+v, %v, want it deferred on busy %s\n%s", r.res, r.err, e.ids[0], e.out)
	}
	after, err := observer.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c, ok := after[e.ids[0]]; len(after) != 1 || !ok || c.Command != "run" {
		t.Fatalf("claims after the combined check = %+v, want only the other claimer's on %s", after, e.ids[0])
	}
	if err := observer.ReleaseClaims(ctx, other, []string{e.ids[0]}); err != nil {
		t.Fatal(err)
	}
}
