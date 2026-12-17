package syncer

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

func TestRunProcessClaimSyncerIsAlive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := stackedGoal(t, false)
	o.Store = rpcStore(t, o.Paths.DB)
	o.Claimer = store.NewClaimerFor("sync", rpcArgs)
	l := newClaimActivityLatch(t)
	o.Cfg.CheckCmd = l.script()
	done := claimActivitySync(o)

	l.wait(t, done)
	observer := rpcStore(t, o.Paths.DB)
	claims, claimsErr := observer.ClaimedTasks(ctx)
	busyErr := observer.ClaimTasks(ctx, store.NewClaimerFor("run", rpcArgs), []string{"g1/b"})
	l.open(t)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if claimsErr != nil {
		t.Fatalf("ClaimedTasks: %v", claimsErr)
	}
	c, ok := claims["g1/b"]
	if !ok || c.Owner != o.Claimer.Owner || c.Command != "run" || !strings.HasPrefix(c.Activity, "sync: ") {
		t.Fatalf("live claim on g1/b during the gate = %+v (present %v), want run by %s with an activity starting sync: ",
			c, ok, o.Claimer.Owner)
	}
	var busy *store.BusyError
	if !errors.As(busyErr, &busy) {
		t.Fatalf("ClaimTasks(g1/b) by another claimer = %v, want *store.BusyError", busyErr)
	}
	if !strings.Contains(busy.Doing, ": sync: ") {
		t.Fatalf("BusyError on g1/b says %q, want it to show the sync activity", busy.Doing)
	}
}
