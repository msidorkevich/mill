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
	l, err := detectLanding(ctx, o, id)
	if err != nil || l.method == "" {
		return false, "", err
	}
	err = l.s.w.WithClaim(ctx, id, l.status, func() error {
		return l.s.land(ctx, id, l.method, l.commit, l.data)
	})
	// land adds to res only once the status and the event are recorded.
	if len(l.res.Landed) == 0 {
		return false, "", err
	}
	return true, l.method, err
}

// Merged reports how task id reached the base branch, with the same detection as LandIfMerged,
// without claiming or recording anything: method is "" when it has not merged or has another
// status. It does not fetch.
func Merged(ctx context.Context, o Options, id string) (method string, err error) {
	l, err := detectLanding(ctx, o, id)
	return l.method, err
}

// landing is what detectLanding found for one task.
type landing struct {
	s              *syncer
	res            *Result
	status         string
	method, commit string // method is "" when the task has not merged
	data           map[string]string
}

// detectLanding runs the merge detection of a sync for the published or verified task id.
func detectLanding(ctx context.Context, o Options, id string) (landing, error) {
	t, err := o.Store.GetTask(ctx, id)
	if err != nil {
		return landing{}, err
	}
	if t.Status != store.TaskPublished && t.Status != store.TaskVerified {
		return landing{}, nil
	}
	br, err := o.Store.GetBranch(ctx, id)
	if err != nil {
		return landing{}, fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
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
	method, commit, err := detect(ctx, id, br)
	if err != nil {
		return landing{}, err
	}
	return landing{s: s, res: &res, status: t.Status, method: method, commit: commit, data: map[string]string{key: sha}}, nil
}
