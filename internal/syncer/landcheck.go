package syncer

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/store"
)

// LandIfMerged marks task id landed when it has reached the base branch, with the detection and
// records of a sync: a task with a recorded published commit by that commit, whatever its
// status, and a verified task with commits of its own by its branch head. It does not fetch:
// it looks at <remote>/<base_branch> as last fetched by the caller, or at the local base branch
// when no remote is set.
//
// It claims the task as sync does and releases the claim; a claim the caller holds with the
// same claimer is kept. A running task that lands (one no live process holds) has its
// return_status cleared. landed is false, and nothing changes, when the task is not merged, is
// landed or dropped, is busy (reported on o.Out) or changed status before it was claimed. It
// does not mark goals landed, restack children or clean up; a sync does.
func LandIfMerged(ctx context.Context, o Options, id string) (landed bool, method string, err error) {
	landed, method, _, err = LandIfMergedOrBusy(ctx, o, id)
	return landed, method, err
}

// LandIfMergedOrBusy is LandIfMerged that also returns the task when it was busy, and so left
// unchanged. A running task cannot be claimed: it is landed only when no live claim holds it
// (store.LandInterruptedRun), e.g. when a crash left it running, with its attempt, before
// recovery; otherwise it is busy, as when a fixer runs on it.
func LandIfMergedOrBusy(ctx context.Context, o Options, id string) (landed bool, method string, busy []Busy, err error) {
	if o.Claimer.Owner == "" {
		o.Claimer = store.NewClaimer("sync")
	}
	l, err := detectLanding(ctx, o, id)
	if err != nil || l.method == "" {
		return false, "", nil, err
	}
	if l.status == store.TaskRunning {
		ok, err := o.Store.LandInterruptedRun(ctx, id, l.s.landReason())
		var be *store.BusyError
		if errors.As(err, &be) {
			l.s.w.Logf("%s: busy (%s); left unchanged", id, be.Doing)
			return false, "", []Busy{{TaskID: id, Doing: be.Doing}}, nil
		}
		if err != nil {
			return false, "", nil, fmt.Errorf("%s merged but recording it as landed failed: %w", id, err)
		}
		if !ok {
			return false, "", nil, nil // recovered or run since it was read: left to the next check
		}
		if err := l.s.landed(ctx, id, l.method, l.commit, l.data); err != nil {
			return true, l.method, nil, err
		}
		return true, l.method, nil, nil
	}
	err = l.s.w.WithClaim(ctx, id, l.status, func() error {
		return l.s.land(ctx, id, l.method, l.commit, l.data)
	})
	busy = l.res.Busy
	// land adds to res only once the status and the event are recorded.
	if len(l.res.Landed) == 0 {
		return false, "", busy, err
	}
	return true, l.method, busy, err
}

// Merged reports how task id reached the base branch, with the same detection as LandIfMerged,
// without claiming or recording anything: method is "" when it has not merged, has neither a
// published commit nor commits of its own, or is landed or dropped. It does not fetch.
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

// detectLanding runs the merge detection of a sync for task id. A task with a recorded
// published commit is checked by that commit whatever its status (published, running under a
// fixer, verified or pending after a recovery, blocked), except landed or dropped; a verified
// task whose published commit has not merged, or that has none, is checked by its branch head.
func detectLanding(ctx context.Context, o Options, id string) (landing, error) {
	t, err := o.Store.GetTask(ctx, id)
	if err != nil {
		return landing{}, err
	}
	if t.Status == store.TaskLanded || t.Status == store.TaskDropped {
		return landing{}, nil
	}
	br, err := o.Store.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) && t.Status != store.TaskPublished && t.Status != store.TaskVerified {
		return landing{}, nil // never ran, so never published
	}
	if err != nil {
		return landing{}, fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	if br.PublishedSHA == "" && t.Status != store.TaskPublished && t.Status != store.TaskVerified {
		return landing{}, nil
	}
	res := newResult(o)
	s := newSyncer(o, &res, nil)
	if o.Cfg.Remote == "" {
		s.upstream = o.Cfg.BaseBranch
	}
	l := landing{s: s, res: &res, status: t.Status}
	if br.PublishedSHA != "" || t.Status == store.TaskPublished {
		if l.method, l.commit, err = s.publishedLanding(ctx, id, br); err != nil {
			return landing{}, err
		}
		l.data = map[string]string{"published_sha": br.PublishedSHA}
	}
	if l.method == "" && t.Status == store.TaskVerified {
		if l.method, l.commit, err = s.mergedLanding(ctx, id, br); err != nil {
			return landing{}, err
		}
		l.data = map[string]string{"head_sha": br.HeadSHA}
	}
	return l, nil
}
