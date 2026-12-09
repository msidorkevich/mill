package mergewatch

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/claimwork"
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

func TestRunProcessClaimMergewatchIsAlive(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare := fixture(t, "t")
	mergeOnForge(t, bare, "t")
	o.Store = rpcStore(t, o.Paths.DB)
	holder := store.NewClaimerFor("mergewatch", rpcArgs)

	// The claim the merge check takes on a task, held by a mergewatch inside `mill run g81`.
	w := claimwork.Worker{Store: o.Store, Claimer: holder, OnBusy: func(id, doing string) {
		t.Errorf("%s busy for the holder: %s", id, doing)
	}}
	var claims map[string]store.TaskClaim
	var busyErr error
	err := w.WithClaim(ctx, "t", store.TaskPublished, func() error {
		if err := w.Activity(ctx, "t", "landing check"); err != nil {
			return err
		}
		var err error
		claims, err = o.Store.ClaimedTasks(ctx)
		if err != nil {
			return err
		}
		busyErr = o.Store.ClaimTasks(ctx, store.NewClaimerFor("run", rpcArgs), []string{"t"})
		// A merge check by another process sees the claim as live and leaves t alone.
		res, err := Check(ctx, Options{Store: o.Store, Cfg: o.Cfg, Paths: o.Paths,
			Claimer: store.NewClaimerFor("mergewatch", rpcArgs), Now: o.Now})
		if err != nil {
			return err
		}
		if len(res.Landed) != 0 || len(res.Busy) != 1 || res.Busy[0].TaskID != "t" ||
			!strings.HasSuffix(res.Busy[0].Doing, ": mergewatch: landing check") {
			t.Errorf("merge check while t is claimed = %+v, want t busy with mergewatch: landing check", res)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	c, ok := claims["t"]
	if !ok || c.Owner != holder.Owner || c.Command != "run" || c.Activity != "mergewatch: landing check" {
		t.Fatalf("live claim on t = %+v (present %v), want run by %s with activity mergewatch: landing check", c, ok, holder.Owner)
	}
	var busy *store.BusyError
	if !errors.As(busyErr, &busy) {
		t.Fatalf("ClaimTasks(t) by another claimer = %v, want *store.BusyError", busyErr)
	}
	if !strings.HasSuffix(busy.Doing, ": mergewatch: landing check") {
		t.Fatalf("BusyError on t says %q, want it to end with the activity mergewatch: landing check", busy.Doing)
	}
	if got := status(t, o, "t"); got != store.TaskPublished {
		t.Fatalf("status of t = %s, want published while the claim was held", got)
	}

	// Once the claim is released, a merge check in the same process lands t.
	o.Claimer = holder
	res, err := Check(ctx, o)
	if err != nil || len(res.Landed) != 1 {
		t.Fatalf("merge check after the release = %+v, %v; want t landed", res, err)
	}
}
