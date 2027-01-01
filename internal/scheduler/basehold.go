package scheduler

import (
	"context"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/reach"
	"github.com/msidorkevich/mill/internal/store"
)

// baseHoldListMax bounds the failing tests a base-red wait names; the rest are counted.
const baseHoldListMax = 5

// baseHold is where a run stands with a red base branch (store.BaseCI of RepoDir): the hold
// decision of each task, made once per base head, so Options.BaseReach runs at most once per
// task per head.
type baseHold struct {
	// head is the base head the decisions are for; a new head starts over.
	head string
	// decisions are the waits of the tasks decided at head, zero for a task that is not held.
	decisions map[string]store.Wait
}

// readBase returns the base CI state of RepoDir when it is red, nil otherwise. While the base
// is not red it releases the hold: the base-red waits this run recorded are cleared, so
// the held tasks start in this poll.
func (s *Scheduler) readBase(bg context.Context, st *runState) (*store.BaseCI, error) {
	if st.o.RepoDir == "" {
		return nil, nil
	}
	b, ok, err := s.Store.BaseCI(bg, st.o.RepoDir)
	if err != nil {
		return nil, err
	}
	if ok && b.State == store.BaseCIRed {
		return &b, nil
	}
	if st.base == nil {
		return nil, nil
	}
	st.base = nil
	cleared, err := s.releaseWaits(bg, st, store.WaitBaseRed, "")
	if err != nil {
		return nil, err
	}
	if cleared {
		s.logf("base branch is no longer red; starting the tasks it held")
	}
	return nil, nil
}

// baseHeldWait returns the wait of ready pending task t while base is red, the zero wait when t
// may start: when what its owns reach at the base head (reach.OwnPaths through
// Options.BaseReach) reaches a failing package, when the reach is Unknown or Everything or
// could not be decided, or when a failing check names no package. A docs task and owns that
// are only docs are never held.
func (s *Scheduler) baseHeldWait(ctx context.Context, st *runState, base *store.BaseCI, t store.Task) store.Wait {
	if t.Kind == "docs" {
		return store.Wait{}
	}
	if st.base == nil || st.base.head != base.HeadSHA {
		st.base = &baseHold{head: base.HeadSHA, decisions: map[string]store.Wait{}}
	}
	if w, ok := st.base.decisions[t.ID]; ok {
		return w
	}
	if fixes, err := s.Store.FlakyFixes(ctx, t.GoalID); err != nil {
		s.logf("%s: cannot tell whether its goal is a flaky-fix goal: %v; deciding by what its owns reach", t.ID, err)
	} else if len(fixes) > 0 {
		st.base.decisions[t.ID] = store.Wait{}
		return store.Wait{}
	}
	fn := st.o.BaseReach
	if fn == nil {
		cfg := st.o.ReachConfig
		if cfg == nil {
			cfg = &config.Config{}
		}
		fn = func(ctx context.Context, head string, paths []string) (reach.Result, error) {
			return reach.ReachPaths(ctx, cfg, st.o.RepoDir, head, paths)
		}
	}
	res, err := fn(ctx, base.HeadSHA, reach.OwnPaths(t.Owns))
	if err != nil && ctx.Err() != nil {
		// The run is ending: hold the task without deciding for this head.
		return baseRedWait(base, allFailing(base))
	}
	var w store.Wait
	switch {
	case err != nil:
		s.logf("%s: cannot tell what its owns reach on the red base branch: %v; holding it until the base is green", t.ID, err)
		w = baseRedWait(base, allFailing(base))
	case res.DocsOnly:
	case res.Unknown || res.Everything || unnamedFailure(base):
		w = baseRedWait(base, allFailing(base))
	default:
		var hit []string
		for _, c := range base.Checks {
			for _, ft := range c.Tests {
				if res.Reaches(ft.Pkg) {
					hit = append(hit, ft.Pkg+" "+ft.Name)
				}
			}
		}
		if len(hit) > 0 {
			w = baseRedWait(base, hit)
		}
	}
	st.base.decisions[t.ID] = w
	if !w.IsZero() {
		s.logf("%s: held: %s", t.ID, w.Text())
	}
	return w
}

// unnamedFailure reports whether a failing check of base names no package: its tests were
// not named, or one of them has no package. A red base without failing checks names none either.
func unnamedFailure(base *store.BaseCI) bool {
	if len(base.Checks) == 0 {
		return true
	}
	for _, c := range base.Checks {
		if !c.Named || len(c.Tests) == 0 {
			return true
		}
		for _, ft := range c.Tests {
			if ft.Pkg == "" {
				return true
			}
		}
	}
	return false
}

// allFailing names every failure of base: "pkg Test" for a named test, the check's name for a
// check whose tests were not named.
func allFailing(base *store.BaseCI) []string {
	var out []string
	for _, c := range base.Checks {
		if !c.Named || len(c.Tests) == 0 {
			out = append(out, c.Name)
			continue
		}
		for _, ft := range c.Tests {
			out = append(out, strings.TrimSpace(ft.Pkg+" "+ft.Name))
		}
	}
	return out
}

// baseRedWait is the wait of a task held by red base for the failures named.
func baseRedWait(base *store.BaseCI, failing []string) store.Wait {
	shown := failing[:min(len(failing), baseHoldListMax)]
	list := strings.Join(shown, ", ")
	if n := len(failing) - len(shown); n > 0 {
		list += fmt.Sprintf(" and %d more", n)
	}
	return store.Wait{Kind: store.WaitBaseRed, Ref: base.Branch, Head: base.HeadSHA, Detail: list}
}
