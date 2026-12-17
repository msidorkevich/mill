package reconcile

import (
	"context"
	"errors"
	"fmt"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Verdict is what Recheck found: Proceed, or Stale with the reason the action no longer fits.
// The zero Verdict, returned with an error, is neither.
type Verdict struct {
	Proceed bool
	Reason  string // why the action is stale
}

// Proceed is the Verdict of an action whose task is as it was decided on.
var Proceed = Verdict{Proceed: true}

// Stale is the Verdict of an action whose task changed since the snapshot, for reason.
func Stale(reason string) Verdict { return Verdict{Reason: reason} }

// Stale reports whether v says the action is stale.
func (v Verdict) Stale() bool { return !v.Proceed && v.Reason != "" }

// Recheck reloads a's task right before the executor acts on it and tells whether it is still
// as a.Expect says. It returns Stale when the task's status or head changed, when it merged
// since the snapshot (for any action but Land), when a parent's status or head changed, or
// when the forge state of its published parent (publish.ParentState) differs from the one the
// action was decided on; a parent whose forge state was unknown is stale once it merged or
// vanished. A change among the published statuses (store.SameStatus), e.g. a CI result recorded
// meanwhile, is no change. A changed task is never an error: an error is a check that cannot
// decide (the store, the fetch, the remote or the forge failed), and never comes with Proceed.
//
// It calls d.BeforeAct first, and fetches the remote when the pass's last fetch is older than
// d.MergeRecheckInterval.
func Recheck(ctx context.Context, d Deps, a Action) (Verdict, error) {
	if d.BeforeAct != nil {
		d.BeforeAct(a)
	}
	if err := d.check(); err != nil {
		return Verdict{}, err
	}
	if err := d.fetch(ctx, a); err != nil {
		return Verdict{}, err
	}
	t, err := d.Store.GetTask(ctx, a.TaskID)
	if errors.Is(err, store.ErrNotFound) {
		return Stale(fmt.Sprintf("task %s no longer exists", a.TaskID)), nil
	}
	if err != nil {
		return Verdict{}, fmt.Errorf("reload %s before its %s: %w", a.TaskID, a.Kind, err)
	}
	if !store.SameStatus(t.Status, a.Expect.Status) {
		return Stale(fmt.Sprintf("its status changed from %s to %s since the snapshot", a.Expect.Status, t.Status)), nil
	}
	br, err := d.branch(ctx, a.TaskID)
	if err != nil {
		return Verdict{}, fmt.Errorf("reload the branch of %s before its %s: %w", a.TaskID, a.Kind, err)
	}
	if br.HeadSHA != a.Expect.HeadSHA {
		return Stale(fmt.Sprintf("its head moved from %s to %s since the snapshot", strx.ShortN(a.Expect.HeadSHA, 7), strx.ShortN(br.HeadSHA, 7))), nil
	}
	if a.Kind == Land {
		return Proceed, nil
	}
	if mergeChecked(t.Status, br.PublishedSHA) {
		method, commit, err := d.DetectMerge(ctx, a.TaskID)
		if err != nil {
			return Verdict{}, fmt.Errorf("check whether %s merged before its %s: %w; check the remote and run the pass again", a.TaskID, a.Kind, err)
		}
		if method != "" {
			return Stale(fmt.Sprintf("it merged into %s in %s (%s) since the snapshot", d.Cfg.BaseBranch, strx.ShortN(commit, 7), method)), nil
		}
	}

	published := false
	for _, pe := range a.Expect.Parents {
		pt, err := d.Store.GetTask(ctx, pe.ID)
		if errors.Is(err, store.ErrNotFound) {
			return Stale(fmt.Sprintf("its dependency %s no longer exists", pe.ID)), nil
		}
		if err != nil {
			return Verdict{}, fmt.Errorf("reload %s, a dependency of %s: %w", pe.ID, a.TaskID, err)
		}
		if !store.SameStatus(pt.Status, pe.Status) {
			return Stale(fmt.Sprintf("its dependency %s changed from %s to %s since the snapshot", pe.ID, pe.Status, pt.Status)), nil
		}
		pb, err := d.branch(ctx, pe.ID)
		if err != nil {
			return Verdict{}, fmt.Errorf("reload the branch of %s, a dependency of %s: %w", pe.ID, a.TaskID, err)
		}
		if pb.HeadSHA != pe.HeadSHA {
			return Stale(fmt.Sprintf("the head of its dependency %s moved from %s to %s since the snapshot", pe.ID, strx.ShortN(pe.HeadSHA, 7), strx.ShortN(pb.HeadSHA, 7))), nil
		}
		published = published || store.IsPublished(pt.Status)
	}
	if !published {
		return Proceed, nil
	}
	return d.recheckParentForge(ctx, a)
}

// recheckParentForge compares what publish.ParentState says of the published parent a's task
// is stacked on with the forge state a was decided on.
func (d Deps) recheckParentForge(ctx context.Context, a Action) (Verdict, error) {
	ps, err := publish.ParentState(ctx, d.publishOptions(), a.TaskID)
	var re *publish.RefusedError
	if errors.As(err, &re) {
		if forgeExpected(a) {
			// E.g. its verified parent is not approved or not empty any more.
			return Stale("it is no longer stacked on the review branch of a published parent"), nil
		}
		// Not stacked on its parent's review yet (a restack is due), as in the snapshot,
		// which could not read the forge state either: the action was not decided on it.
		return Proceed, nil
	}
	if err != nil {
		return Verdict{}, fmt.Errorf("check the published parent of %s before its %s: %w", a.TaskID, a.Kind, err)
	}
	got, ok := forgeOf(ps.State)
	if !ok {
		if forgeExpected(a) {
			return Stale("it is no longer stacked on the review branch of a published parent"), nil
		}
		return Proceed, nil
	}
	want := ForgeUnknown
	for _, pe := range a.Expect.Parents {
		if pe.ID == ps.ParentID {
			want = pe.Forge
		}
	}
	if want == got || (want == ForgeUnknown && got == ForgeOpen) {
		return Proceed, nil
	}
	return Stale(fmt.Sprintf("%s, the review branch of its parent %s, is now %s on %s, not %s", ps.Ref, ps.ParentID, got, d.Cfg.Remote, want)), nil
}

// forgeExpected reports whether a was decided on a known forge state of a parent.
func forgeExpected(a Action) bool {
	for _, pe := range a.Expect.Parents {
		if pe.Forge != ForgeUnknown {
			return true
		}
	}
	return false
}

// branch is the branch row of task id, empty when it has none.
func (d Deps) branch(ctx context.Context, id string) (store.Branch, error) {
	br, err := d.Store.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return store.Branch{}, nil
	}
	return br, err
}

// fetch fetches the remote unless the pass fetched it less than MergeRecheckInterval ago. A
// failed fetch is an error: the task is not taken for unchanged.
func (d Deps) fetch(ctx context.Context, a Action) error {
	interval := d.MergeRecheckInterval
	if interval == 0 {
		interval = DefaultMergeRecheckInterval
	}
	f := d.Fetched
	if f == nil {
		f = &Fetched{}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	now := d.now()
	if interval > 0 && !f.last.IsZero() && now.Sub(f.last) < interval {
		return nil
	}
	if err := gitx.FetchRetry(ctx, d.Fetch, d.Sleep, d.Paths.Root, d.Cfg.Remote); err != nil {
		return fmt.Errorf("fetch %s to re-check %s before its %s: %w", d.Cfg.Remote, a.TaskID, a.Kind, err)
	}
	f.last = now
	return nil
}
