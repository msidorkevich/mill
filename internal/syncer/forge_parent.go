package syncer

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// LandParent is publish.Options.LandParent for a sync with options o: it fetches the remote
// and lands the parent parentID, whose review the forge reported merged, with the merge
// detection and landing steps of `mill sync`, under the parent's claim. A parent claimed
// elsewhere is not landed: landed is false and err nil, so the child waits. When the parent's
// review is not in the base branch after the fetch, the error says so and names `mill sync`.
func LandParent(o Options) func(ctx context.Context, parentID string) (bool, error) {
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("sync")
	}
	return func(ctx context.Context, parentID string) (bool, error) {
		res := newResult(o)
		return newSyncer(o, &res, nil).landParent(ctx, parentID)
	}
}

// landParent is LandParent for the syncer: a landing is recorded in its result.
func (s *syncer) landParent(ctx context.Context, parentID string) (bool, error) {
	root, remote, base := s.Paths.Root, s.Cfg.Remote, s.Cfg.BaseBranch
	if err := gitx.Fetch(ctx, root, remote); err != nil {
		return false, fmt.Errorf("fetch %s to land %s: %w; make sure %s can be reached, then run `mill sync`", remote, parentID, err, remote)
	}
	dt, err := s.Store.GetTask(ctx, parentID)
	if err != nil {
		return false, err
	}
	if dt.Status == store.TaskLanded {
		return true, nil
	}
	if dt.Status != store.TaskPublished && dt.Status != store.TaskBlocked {
		s.w.Logf("%s: the forge reports its review merged, but it is %s, so it is not landed yet; run `mill sync` once it settles", parentID, dt.Status)
		return false, nil
	}
	db, err := s.Store.GetBranch(ctx, parentID)
	if err != nil {
		return false, fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", parentID, dt.Status, err)
	}
	if db.PublishedSHA == "" {
		return false, fmt.Errorf("the forge reports the review of %s merged, but mill has no published commit of %s to find in %s; run `mill sync`", parentID, parentID, base)
	}
	method, commit, err := s.landedBy(ctx, parentID, db.PublishedSHA)
	if err != nil {
		return false, fmt.Errorf("merge detection for %s: %w; run `mill sync`", parentID, err)
	}
	if method == "" {
		return false, fmt.Errorf("the forge reports %s, the review of %s, merged, but %s does not contain it after fetching %s, so %s cannot be recorded landed; run `mill sync` once %s has the merge",
			db.PublishedRef, parentID, s.upstream, remote, parentID, base)
	}
	err = s.w.WithClaim(ctx, parentID, dt.Status, func() error {
		return s.land(ctx, parentID, method, commit, map[string]string{"published_sha": db.PublishedSHA})
	})
	if err != nil {
		return false, err
	}
	pt, err := s.Store.GetTask(ctx, parentID)
	if err != nil {
		return false, err
	}
	return pt.Status == store.TaskLanded, nil
}

// forgeGuard asks the forge whether the review of the published parent dt (branch db) of the
// published task t was merged. When it was, the parent is landed (landParent) and t is
// restacked onto the base branch and published there, or, when the parent is busy, left
// published and listed in Result.NeedsRepublish; handled is true either way. When the status
// hook does not answer the query, unanswered is true and the caller falls back to its git
// check. An error means the merge could not be landed; nothing was published.
func (s *syncer) forgeGuard(ctx context.Context, t store.Task, dt store.Task, db store.Branch) (handled, unanswered bool, err error) {
	ref := db.PublishedRef
	runner := hook.Runner{Store: s.Store, Cfg: s.Cfg, Root: s.Paths.Root, Stderr: s.Stderr, Now: s.Now}
	merged := false
	s.serialized(func() {
		st, qerr := hook.QueryPRState(ctx, runner, ref)
		if qerr != nil {
			s.w.Logf("%s: whether %s, the review branch of its parent %s, was merged cannot be told by the forge (%v); checking with git instead", t.ID, ref, dt.ID, qerr)
			unanswered = true
			return
		}
		if merged = st.State == "merged"; merged {
			if _, err = s.landParent(ctx, dt.ID); err != nil {
				err = fmt.Errorf("%s was not published: %w", t.ID, err)
			}
		}
	})
	if err != nil || !merged {
		return false, unanswered, err
	}
	return true, false, s.restackOntoLandedParent(ctx, t, dt, db)
}
