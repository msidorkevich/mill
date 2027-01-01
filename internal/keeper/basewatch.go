package keeper

import (
	"context"
	"fmt"
	"slices"
	"sync"

	"github.com/msidorkevich/mill/internal/baserepair"
	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// baseWatchLogged holds the repository roots and base heads whose status hook failure was
// already logged, so that a failing hook is reported once per head, not at every pass.
var baseWatchLogged sync.Map // baseWatchKey -> struct{}

type baseWatchKey struct{ root, head string }

// RefreshBase fetches the configured remote and records the base CI state of the current remote
// base head, without a goal pass: the same read a pass makes at its end (the status hook, then
// RecordBaseCI; a hook failure is logged once per head and changes nothing), and for a red head
// the same re-run decision (baserepair.Act). Without a status hook it does nothing and returns
// nil. A failed fetch is an error.
func RefreshBase(ctx context.Context, o Options) error {
	if o.Cfg.Status == "" {
		return nil
	}
	if err := gitx.FetchRetry(ctx, o.Fetch, o.Sleep, o.Paths.Root, o.Cfg.Remote); err != nil {
		return fmt.Errorf("fetch %s to read the CI of its base branch %q: %w; check the network and that the remote %q is reachable, then run it again",
			o.Cfg.Remote, o.Cfg.BaseBranch, err, o.Cfg.Remote)
	}
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch}
	return k.watchBase(ctx)
}

// watchBase reads the CI status of the remote base head (already fetched by the pass) with the
// status hook and records it as the base CI state: red with the failing checks, their parsed
// tests and the run URL, green, or pending. It skips a head whose stored state is final (green);
// red and pending are never final, so they are read again at each pass.
// A recorded red state is then handed to baserepair.Act, which asks the status hook to re-run
// the failed CI and drafts the fix goal of a test that fails again; its error is returned.
// A hook error is logged once per head and changes nothing. Without a status hook it does nothing.
func (k *keeper) watchBase(ctx context.Context) error {
	if k.Cfg.Status == "" {
		return nil
	}
	head, err := gitx.RevParse(ctx, k.Paths.Root, k.upstream)
	if err != nil {
		return fmt.Errorf("read the base head %s to watch its CI: %w; fetch the remote %q and check that branch %q exists on it",
			k.upstream, err, k.Cfg.Remote, k.Cfg.BaseBranch)
	}
	root := k.Paths.Root
	old, had, err := k.Store.BaseCI(ctx, root)
	if err != nil {
		return err
	}
	if had && old.HeadSHA == head && old.State == store.BaseCIGreen {
		return nil
	}
	r := hook.Runner{Store: k.Store, Cfg: k.Cfg, Root: root, Stderr: k.Stderr, Now: k.Now}
	st, err := hook.BaseStatus(ctx, r, k.Cfg, root, head)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, dup := baseWatchLogged.LoadOrStore(baseWatchKey{root, head}, struct{}{}); !dup && k.Stderr != nil {
			fmt.Fprintf(k.Stderr, "base CI of %s at %s not read: %v; the stored base CI state is unchanged, fix the status hook and the next pass reads it again\n",
				k.upstream, head, err)
		}
		return nil
	}
	b := store.BaseCI{Branch: k.Cfg.BaseBranch, HeadSHA: head, RunURL: st.URL}
	pending := slices.ContainsFunc(st.Checks, func(c hook.StatusCheck) bool { return c.State == "pending" })
	switch st.State {
	case "failure":
		b.State = store.BaseCIRed
		b.Checks = []store.BaseCICheck{}
		for _, c := range st.Checks {
			if c.State != "failure" {
				continue
			}
			tests, named := cistatus.FailingTests(c.Log)
			bc := store.BaseCICheck{Name: c.Name, URL: c.URL, Named: named && len(tests) > 0, Tests: []store.BaseCITest{}}
			for _, t := range tests {
				bc.Tests = append(bc.Tests, store.BaseCITest{Pkg: t.Pkg, Name: t.Name})
			}
			b.Checks = append(b.Checks, bc)
		}
	case "success", "none":
		b.State = store.BaseCIGreen
	case "pending":
		b.State = store.BaseCIPending
	default:
		return fmt.Errorf("the status hook reported the unknown state %q for the base head %s; fix the hook to print one of success, pending, failure or none", st.State, head)
	}
	if _, err := k.Store.RecordBaseCI(ctx, root, b); err != nil {
		return err
	}
	if b.State != store.BaseCIRed {
		return nil
	}
	return baserepair.Act(ctx, baserepair.Options{Store: k.Store, Cfg: k.Cfg, Root: root, Out: k.Out, Stderr: k.Stderr, Now: k.Now}, b, pending)
}
