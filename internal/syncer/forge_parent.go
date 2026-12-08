package syncer

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/gitx"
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

// DetectLanding is publish.Options.DetectLanding for a sync with options o: the merge
// detection of `mill sync` (patch, squash and ancestor) on the task id's published commit.
// It runs on the remote-tracking base branch as last fetched.
func DetectLanding(o Options) func(ctx context.Context, id string) (method, commit string, err error) {
	return func(ctx context.Context, id string) (string, string, error) {
		res := newResult(o)
		return newSyncer(o, &res, nil).detectMerge(ctx, id)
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
