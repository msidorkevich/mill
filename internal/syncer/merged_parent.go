package syncer

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// parentState is what guardParents found out about the review branch of one published parent.
type parentState struct {
	gone           bool   // the review branch is no longer on the remote
	merged         bool   // its tip is in the remote base branch
	method, commit string // how the parent's published review reached the base branch; "" when it has not
}

// guardParents runs right before the published task t is re-published: it asks the remote
// (git ls-remote) whether the review branch of each published dependency is still open, so
// that t is never published into a parent branch that was merged or deleted after the sync
// fetched. With forge queries configured it first asks the forge (forgeGuard). When a parent
// landed it is recorded landed, t is restacked onto the base branch and published from there
// (its hook names the parent's branch as previous_base), and handled is true. When the
// parent's branch was merged or deleted but its review is not in the base branch, t is
// blocked and handled is true. An error means the remote could not be queried or a merge the
// forge reported could not be landed; nothing was published. forge is false when the status
// hook did not answer a forge query, so the publish must not ask it again. The caller holds
// t's claim and must not hold the stack's publish serialization.
func (s *syncer) guardParents(ctx context.Context, t store.Task) (handled, forge bool, err error) {
	forge = true
	deps, err := s.Store.TaskDeps(ctx, t.ID)
	if err != nil {
		return false, forge, err
	}
	for _, dep := range deps {
		dt, err := s.Store.GetTask(ctx, dep)
		if err != nil {
			return false, forge, err
		}
		if dt.Status != store.TaskPublished {
			continue // a landed parent puts t on the base branch; any other is refused by publish
		}
		db, err := s.Store.GetBranch(ctx, dep)
		if err != nil {
			return false, forge, fmt.Errorf("dependency %s of %s has no branch: %w", dep, t.ID, err)
		}
		if db.PublishedRef == "" || db.PublishedSHA == "" {
			continue // publish refuses it with the reason
		}
		if hook.ForgeQueries(s.Cfg) && forge {
			// The forge knows of a merge before git can tell it reached the base branch.
			handled, unanswered, err := s.forgeGuard(ctx, t, dt, db)
			if err != nil || handled {
				return handled, forge, err
			}
			forge = !unanswered
		}
		var ps parentState
		s.serialized(func() { ps, err = s.parentState(ctx, t.ID, dt.ID, db) })
		if err != nil {
			return false, forge, err
		}
		switch {
		case ps.method != "":
			return true, forge, s.landParentFirst(ctx, t, dt, db, ps)
		case ps.gone || ps.merged:
			what := "deleted"
			if ps.merged {
				what = "merged into " + s.Cfg.BaseBranch
			}
			return true, forge, s.w.Block(ctx, t.ID, fmt.Sprintf("sync: not re-published: %s, the review branch of its parent %s, was %s on %s, but the review of %s is not in %s, so there is no branch for the pull request of %s to target; find out what happened to the review of %s, then run `mill sync`",
				db.PublishedRef, dt.ID, what, s.Cfg.Remote, dt.ID, s.Cfg.BaseBranch, t.ID, dt.ID))
		}
	}
	return false, forge, nil
}

// parentState queries the remote for the review branch of the published parent (branch db)
// of task id and for the base branch, fetches when either moved since the last fetch, and runs
// the merge detection of a sync on the parent's published review.
func (s *syncer) parentState(ctx context.Context, id, parent string, db store.Branch) (parentState, error) {
	root, remote, base, ref := s.Paths.Root, s.Cfg.Remote, s.Cfg.BaseBranch, db.PublishedRef
	unknown := func(what string, err error) error {
		return fmt.Errorf("%s was not published: whether %s, the review branch of its parent %s, is still open on %s cannot be told (%s failed: %w); nothing was pushed. Make sure %s can be reached, then run `mill sync` again",
			id, ref, parent, remote, what, err, remote)
	}
	refSHA, exists, err := gitx.RemoteBranchSHA(ctx, root, remote, ref)
	if err != nil {
		return parentState{}, unknown("git ls-remote "+remote+" "+ref, err)
	}
	baseSHA, ok, err := gitx.RemoteBranchSHA(ctx, root, remote, base)
	if err != nil {
		return parentState{}, unknown("git ls-remote "+remote+" "+base, err)
	}
	if !ok {
		return parentState{}, fmt.Errorf("%s was not published: remote %s has no branch %s, so whether its parent %s landed cannot be told; push %s to %s, then run `mill sync` again",
			id, remote, base, parent, base, remote)
	}
	// The sync fetched before it started; the remote may have moved since.
	localBase, err := gitx.Run(ctx, root, "for-each-ref", "--format=%(objectname)", "refs/remotes/"+s.upstream)
	if err != nil {
		return parentState{}, fmt.Errorf("look up refs/remotes/%s: %w", s.upstream, err)
	}
	localRef, err := gitx.Run(ctx, root, "for-each-ref", "--format=%(objectname)", "refs/remotes/"+remote+"/"+ref)
	if err != nil {
		return parentState{}, fmt.Errorf("look up refs/remotes/%s/%s: %w", remote, ref, err)
	}
	if localBase != baseSHA || localRef != refSHA {
		if err := gitx.Fetch(ctx, root, remote); err != nil {
			return parentState{}, unknown("fetch "+remote, err)
		}
	}
	ps := parentState{gone: !exists}
	if exists {
		in, err := gitx.IsAncestor(ctx, root, refSHA, baseSHA)
		if err != nil {
			return parentState{}, fmt.Errorf("%s was not published: check whether %s was merged into %s on %s: %w; run `mill sync` again", id, ref, base, remote, err)
		}
		ps.merged = in
	}
	method, commit, err := s.publishedLanding(ctx, parent, db)
	if err != nil {
		return parentState{}, fmt.Errorf("%s was not published: %w; run `mill sync` again", id, err)
	}
	ps.method, ps.commit = method, commit
	return ps, nil
}

// landParentFirst records the parent dt (branch db) of the published task t landed, as ps
// found, then restacks t onto the base branch, re-runs its gate and publishes it targeting the
// base branch. When the parent cannot be landed now (it is busy), t is left published and
// listed in Result.NeedsRepublish.
func (s *syncer) landParentFirst(ctx context.Context, t store.Task, dt store.Task, db store.Branch, ps parentState) error {
	err := s.w.WithClaim(ctx, dt.ID, store.TaskPublished, func() error {
		return s.land(ctx, dt.ID, ps.method, ps.commit, map[string]string{"published_sha": db.PublishedSHA})
	})
	if err != nil {
		return err
	}
	return s.restackOntoLandedParent(ctx, t, dt, db)
}

// restackOntoLandedParent restacks the published task t onto the base branch, re-runs its gate
// and publishes it targeting the base branch, once its parent dt (branch db) was to be landed.
// When dt is not landed (it was busy), t is left published and listed in
// Result.NeedsRepublish.
func (s *syncer) restackOntoLandedParent(ctx context.Context, t store.Task, dt store.Task, db store.Branch) error {
	pt, err := s.Store.GetTask(ctx, dt.ID)
	if err != nil {
		return err
	}
	if pt.Status != store.TaskLanded {
		reason := fmt.Sprintf("its parent %s was merged into %s on %s but could not be recorded landed yet (it is %s or busy)", dt.ID, s.Cfg.BaseBranch, s.Cfg.Remote, pt.Status)
		s.res.NeedsRepublish = append(s.res.NeedsRepublish, NeedsRepublish{TaskID: t.ID, After: dt.ID, Reason: reason})
		s.w.Logf("%s: not re-published yet: %s; run `mill sync` again", t.ID, reason)
		return nil
	}
	// The task itself may have landed meanwhile: it is not restacked or published then.
	if err := s.w.Gone(ctx, t.ID); err != nil {
		return err
	}
	br, err := s.Store.GetBranch(ctx, t.ID)
	if err != nil {
		return fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", t.ID, t.Status, err)
	}
	tip, err := gitx.RevParse(ctx, s.Paths.Root, "refs/remotes/"+s.upstream)
	if err != nil {
		return fmt.Errorf("read %s to restack %s onto it: %w; run `mill sync` again", s.upstream, t.ID, err)
	}
	s.w.Logf("%s: its parent %s landed in %s, so it is restacked onto %s instead of published into %s", t.ID, dt.ID, s.Cfg.BaseBranch, s.Cfg.BaseBranch, db.PublishedRef)
	// The restack, gate and publish run inline: this already is the task's deferred work.
	ts := *s
	ts.serial, ts.step = s.serialize(), nil
	return ts.rebase(ctx, t, br, s.Cfg.BaseBranch, tip, true)
}

// serialize is how the publishes of a pipelined goal are serialized; nil when they are not.
func (s *syncer) serialize() func(func()) {
	if s.step != nil {
		return s.step.Serialize
	}
	return s.serial
}

// serialized runs fn as serialize says.
func (s *syncer) serialized(fn func()) {
	if f := s.serialize(); f != nil {
		f(fn)
		return
	}
	fn()
}
