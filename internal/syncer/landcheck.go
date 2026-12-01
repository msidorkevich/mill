package syncer

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// LandIfMerged marks task id landed when it has reached the base branch, with the detection and
// records of a sync: a published task by its published commit, a verified task with commits of
// its own by its branch head. It does not fetch: it looks at <remote>/<base_branch> as last
// fetched by the caller, or at the local base branch when no remote is set.
//
// It claims the task as sync does and releases the claim, so the caller must not hold it.
// landed is false, and nothing changes, when the task is not merged, has another status, is
// busy (reported on o.Out) or changed status before it was claimed. It does not mark goals
// landed, restack children or clean up; a sync does.
func LandIfMerged(ctx context.Context, o Options, id string) (landed bool, method string, err error) {
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("sync")
	}
	t, err := o.Store.GetTask(ctx, id)
	if err != nil {
		return false, "", err
	}
	if t.Status != store.TaskPublished && t.Status != store.TaskVerified {
		return false, "", nil
	}
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		return false, "", fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	res := newResult(o)
	s := newSyncer(o, &res, nil)
	if o.Cfg.Remote == "" {
		s.upstream = o.Cfg.BaseBranch
	}
	detect, key, sha := s.publishedLanding, "published_sha", br.PublishedSHA
	if t.Status == store.TaskVerified {
		detect, key, sha = s.mergedLanding, "head_sha", br.HeadSHA
	}
	found, commit, err := detect(ctx, id, br)
	if err != nil || found == "" {
		return false, "", err
	}
	err = s.w.WithClaim(ctx, id, t.Status, func() error {
		return s.land(ctx, id, found, commit, map[string]string{key: sha})
	})
	// land adds to res only once the status and the event are recorded.
	if len(res.Landed) == 0 {
		return false, "", err
	}
	return true, found, err
}
