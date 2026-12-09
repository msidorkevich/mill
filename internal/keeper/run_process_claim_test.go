package keeper

import (
	"context"
	"errors"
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

func TestRunProcessClaimKeeperCombinedIsAlive(t *testing.T) {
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

	l.wait(t)
	ctx := context.Background()
	observer := rpcStore(t, e.o.Paths.DB)
	claims, claimsErr := observer.ClaimedTasks(ctx)
	other := store.NewClaimerFor("run", rpcArgs)
	busyErrs := map[string]error{}
	for _, id := range e.ids {
		busyErrs[id] = observer.ClaimTasks(ctx, other, []string{id})
	}
	l.open(t)
	r := <-done
	if r.err != nil || !r.res.Ran || !r.res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", r.res, r.err, e.out)
	}
	if claimsErr != nil {
		t.Fatalf("ClaimedTasks: %v", claimsErr)
	}
	for _, id := range e.ids {
		c, ok := claims[id]
		if !ok || c.Owner != e.o.Claimer.Owner || c.Command != "run" || c.Activity != "keep: combined check" {
			t.Fatalf("live claim on %s during the combined check = %+v (present %v), want run by %s with activity keep: combined check",
				id, c, ok, e.o.Claimer.Owner)
		}
		var busy *store.BusyError
		if err := busyErrs[id]; !errors.As(err, &busy) {
			t.Fatalf("ClaimTasks(%s) by another claimer = %v, want *store.BusyError", id, err)
		}
		if !strings.HasSuffix(busy.Doing, ": keep: combined check") {
			t.Fatalf("BusyError on %s says %q, want it to end with the activity keep: combined check", id, busy.Doing)
		}
	}
	after, err := observer.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != 0 {
		t.Fatalf("claims left after the combined check: %+v", after)
	}
}
