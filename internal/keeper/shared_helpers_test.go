package keeper

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// short and publishOptions keep the names the package's older tests call; the code itself
// uses claimwork.
var short = claimwork.Short

func (k *keeper) publishOptions(id string) publish.Options { return k.claims().PublishOptions(id) }

// A context cancelled before a restack locks its worktree stops it there: the body would
// otherwise run unlocked and block the task as not on its branch.
func TestCancelledRestackDoesNotRunOrBlockTheTask(t *testing.T) {
	t.Parallel()
	e := pipelinedRestackKeep(t, 2, runner.Script{})
	tk := pipelinedRestackStatus(t, e.o.Store, "g1/t3")
	br, err := e.o.Store.GetBranch(context.Background(), tk.ID)
	if err != nil {
		t.Fatal(err)
	}
	for name, restack := range map[string]func(ctx context.Context, k *keeper) error{
		"rebase": func(ctx context.Context, k *keeper) error {
			return k.rebase(ctx, tk, br, "origin/main", br.BaseSHA, false)
		},
		"fan-in": func(ctx context.Context, k *keeper) error {
			return k.restack(ctx, tk, br, fanin.Target{Onto: "origin/main", Base: br.Base, BaseSHA: br.BaseSHA})
		},
	} {
		out := &strings.Builder{}
		o := e.o
		o.Out = out
		// Without a claimer no activity is written, so the lock is the first thing that
		// sees the cancelled context.
		o.Claimer = store.Claimer{}
		k := &keeper{Options: o, upstream: "origin/main", res: &Result{}}
		ctx, cancel := context.WithCancel(context.Background())
		cancel()

		err := restack(ctx, k)
		if !errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "block ") {
			t.Errorf("%s: err = %v, want the context error from locking the worktree", name, err)
		}
		if len(k.res.Blocked) != 0 || out.Len() != 0 {
			t.Errorf("%s: blocked = %v, output = %q; want the body not run", name, k.res.Blocked, out)
		}
		after := pipelinedRestackStatus(t, e.o.Store, tk.ID)
		if after.Status != tk.Status || strings.Contains(after.Reason, "is not a checkout of") {
			t.Errorf("%s: task is %s (%q), want it left %s", name, after.Status, after.Reason, tk.Status)
		}
	}
}
