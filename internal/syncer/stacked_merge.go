package syncer

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// MergedIntoLandedParent reports whether the published review of t (whose branch is br) was
// merged into the review branch of a dependency that had already landed: br.PublishedSHA is in
// refs/remotes/<remote>/<PublishedRef> of a landed dependency. Such a review never reaches the
// base branch on its own. The task whose review branch t was published onto through an empty
// dependency counts as one. A dependency whose review branch is not fetched is not a match.
func MergedIntoLandedParent(ctx context.Context, st *store.Store, root, remote string, t store.Task, br store.Branch) (parent store.Task, parentRef string, ok bool, err error) {
	if br.PublishedSHA == "" {
		return store.Task{}, "", false, nil
	}
	deps, err := st.TaskDeps(ctx, t.ID)
	if err != nil {
		return store.Task{}, "", false, err
	}
	if on, ok := strings.CutPrefix(br.PublishedOnto, gitx.ReviewPrefix); ok && !slices.Contains(deps, on) {
		deps = append(deps, on)
	}
	for _, dep := range deps {
		dt, err := st.GetTask(ctx, dep)
		if err != nil {
			return store.Task{}, "", false, err
		}
		if dt.Status != store.TaskLanded {
			continue
		}
		db, err := st.GetBranch(ctx, dep)
		if err != nil {
			return store.Task{}, "", false, fmt.Errorf("dependency %s of %s has no branch: %w", dep, t.ID, err)
		}
		if db.PublishedRef == "" {
			continue
		}
		ref := "refs/remotes/" + remote + "/" + db.PublishedRef
		tip, err := gitx.Run(ctx, root, "for-each-ref", "--format=%(objectname)", ref)
		if err != nil {
			return store.Task{}, "", false, fmt.Errorf("look up %s: %w", ref, err)
		}
		if tip == "" {
			continue // not on the remote (or not fetched): nothing was merged into it
		}
		in, err := gitx.IsAncestor(ctx, root, br.PublishedSHA, tip)
		if err != nil {
			return store.Task{}, "", false, fmt.Errorf("check whether %s's review was merged into %s: %w", t.ID, db.PublishedRef, err)
		}
		if in {
			return dt, db.PublishedRef, true, nil
		}
	}
	return store.Task{}, "", false, nil
}

// MergedIntoLandedParentReason is the block reason of task, whose review was merged into
// parentRef after that branch had already landed in base.
func MergedIntoLandedParentReason(task, parentRef, base string) string {
	return fmt.Sprintf("the review of %s was merged into %s, which had already landed, so its changes are not in %s; open a pull request from %s into %s, merge it, then run `mill sync`",
		task, parentRef, base, parentRef, base)
}
