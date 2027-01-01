package publish

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// ParentStatus is what ParentState found out about the published parent a task is stacked on.
type ParentStatus string

const (
	// ParentNone: the task is not stacked on the review branch of a published parent.
	ParentNone ParentStatus = "none"
	// ParentOpen: the parent's review branch is on the remote and not merged.
	ParentOpen ParentStatus = "open"
	// ParentMergedLanded: the parent's review was merged. Method and Commit say how its
	// published commit reached the base branch; both are "" when only the forge knows of the
	// merge yet (LandParent detects it after fetching).
	ParentMergedLanded ParentStatus = "merged-landed"
	// ParentMergedNotInBase: the parent's review branch is in the remote base branch but its
	// published review is not.
	ParentMergedNotInBase ParentStatus = "merged-not-in-base"
	// ParentGone: the parent's review branch is gone from the remote and its published review
	// is not in the base branch.
	ParentGone ParentStatus = "gone"
)

// methodAncestor is the landing method of a published commit found in the base branch (a merge
// or a fast-forward); it is syncer.MethodAncestor.
const methodAncestor = "ancestor"

// ParentResult is the state of the published parent a task is stacked on.
type ParentResult struct {
	ParentID string // "" for ParentNone
	Ref      string // the parent's review branch, review/<parent>
	State    ParentStatus
	// Method and Commit are how the parent's published review landed, for ParentMergedLanded.
	Method, Commit string
	// Forge is the state of the parent's pull request as the status hook reported it; "" when
	// it was not asked or did not answer.
	Forge string
}

// ParentCheckError is a parent check that could not be decided because one of its steps
// failed. Its message is the one for a check before a push: nothing was pushed. Check and Err
// name the step and its failure for a caller that ran the check after a push.
type ParentCheckError struct {
	Check string // the step that failed, e.g. "git ls-remote origin review/a"
	Err   error
	msg   string
}

func (e *ParentCheckError) Error() string { return e.msg }
func (e *ParentCheckError) Unwrap() error { return e.Err }

// checkFailed is a ParentCheckError for the step check failing with err, reported as msg.
func checkFailed(check string, err error, msg string) error {
	return &ParentCheckError{Check: check, Err: err, msg: msg}
}

// ParentState checks the published parent the task taskID is stacked on (review/<parent>) right
// before a push into it. With forge queries configured it asks the status hook first: a merge
// it reports is ParentMergedLanded. Otherwise, or when the hook does not answer, it asks the
// remote (git ls-remote) for the parent's review branch and the base branch, fetches when
// either moved, tests whether the review branch is in the base branch and runs the merge
// detection of the parent's published commit (Options.DetectLanding). A check that cannot be
// decided returns an error, never ParentOpen.
func ParentState(ctx context.Context, o Options, taskID string) (ParentResult, error) {
	t, err := o.Store.GetTask(ctx, taskID)
	if err != nil {
		return ParentResult{}, err
	}
	br, err := o.Store.GetBranch(ctx, taskID)
	if err != nil {
		return ParentResult{}, fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", taskID, t.Status, err)
	}
	st, err := stackOf(ctx, o.Store, o.Cfg, o.Paths.Root, t, br, o.baseTip)
	if err != nil {
		return ParentResult{}, err
	}
	return parentStateOf(ctx, o, taskID, st)
}

// StackedOn is the task whose review branch the task taskID is published on: its published
// parent, or the one below a parent with no net change. It is "" when the task goes on the
// base branch or the dependency rule refuses it. It asks no remote.
func StackedOn(ctx context.Context, o Options, taskID string) (string, error) {
	t, err := o.Store.GetTask(ctx, taskID)
	if err != nil {
		return "", err
	}
	br, err := o.Store.GetBranch(ctx, taskID)
	if err != nil {
		return "", fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", taskID, t.Status, err)
	}
	st, err := stackOf(ctx, o.Store, o.Cfg, o.Paths.Root, t, br, o.baseTip)
	var re *RefusedError
	if errors.As(err, &re) {
		return "", nil
	}
	return st.parentTask, err
}

// parentStateOf is ParentState for the task taskID stacked as st says.
func parentStateOf(ctx context.Context, o Options, taskID string, st stack) (ParentResult, error) {
	if !strings.HasPrefix(st.onto, gitx.ReviewPrefix) {
		return ParentResult{State: ParentNone}, nil
	}
	ref := st.onto
	res := ParentResult{ParentID: strings.TrimPrefix(ref, gitx.ReviewPrefix), Ref: ref}
	var forgeErr error
	if hook.ForgeQueries(o.Cfg) {
		// The forge knows of a merge before git can tell it reached the base branch.
		state, err := ForgeReviewState(ctx, o, ref)
		if err == nil {
			res.Forge = state
			if state == "merged" {
				res.State = ParentMergedLanded
				return res, nil
			}
		}
		forgeErr = err
	}
	if err := gitParentState(ctx, o, taskID, &res); err != nil {
		return ParentResult{}, err
	}
	if forgeErr != nil && res.State == ParentOpen {
		// git cannot see a merge the forge has not pushed to the base branch yet.
		return ParentResult{}, checkFailed(fmt.Sprintf("the status hook's %s query for %s", hook.EventPRState, ref), forgeErr, fmt.Sprintf(
			"check whether %s (the parent of %s) was merged: %v; nothing was published, publish %s again once the status hook answers %s",
			ref, taskID, forgeErr, taskID, hook.EventPRState))
	}
	return res, nil
}

// ForgeReviewState asks the status hook of o.Cfg for the state of the pull request of the
// review branch ref ("open", "merged", "closed" or "none"). The caller checks
// hook.ForgeQueries first; an error means the hook did not answer, never "not merged".
func ForgeReviewState(ctx context.Context, o Options, ref string) (string, error) {
	runner := hook.Runner{Store: o.Store, Cfg: o.Cfg, Root: o.Paths.Root}
	prs, err := hook.QueryPRState(ctx, runner, ref)
	if err != nil {
		return "", err
	}
	return prs.State, nil
}

// gitParentState sets res.State (and Method and Commit) from what the remote says about the
// parent's review branch res.Ref and the base branch.
func gitParentState(ctx context.Context, o Options, taskID string, res *ParentResult) error {
	root, remote, base, ref, parent := o.Paths.Root, o.Cfg.Remote, o.Cfg.BaseBranch, res.Ref, res.ParentID
	unknown := func(what string, err error) error {
		return checkFailed(what, err, fmt.Sprintf("%s was not published: whether %s, the review branch of its parent %s, is still open on %s cannot be told (%s failed: %v); nothing was pushed. Make sure %s can be reached, then run `mill sync` again",
			taskID, ref, parent, remote, what, err, remote))
	}
	refSHA, exists, err := gitx.RemoteBranchSHA(ctx, root, remote, ref)
	if err != nil {
		return unknown("git ls-remote "+remote+" "+ref, err)
	}
	baseSHA, ok, err := gitx.RemoteBranchSHA(ctx, root, remote, base)
	if err != nil {
		return unknown("git ls-remote "+remote+" "+base, err)
	}
	if !ok {
		return checkFailed("git ls-remote "+remote+" "+base, fmt.Errorf("remote %s has no branch %s", remote, base), fmt.Sprintf(
			"%s was not published: remote %s has no branch %s, so whether its parent %s landed cannot be told; push %s to %s, then run `mill sync` again",
			taskID, remote, base, parent, base, remote))
	}
	// The last fetch may be older than the remote's state.
	localBase, err := gitx.Run(ctx, root, "for-each-ref", "--format=%(objectname)", "refs/remotes/"+remote+"/"+base)
	if err != nil {
		return checkFailed("git for-each-ref refs/remotes/"+remote+"/"+base, err, fmt.Sprintf("look up refs/remotes/%s/%s: %v", remote, base, err))
	}
	localRef, err := gitx.Run(ctx, root, "for-each-ref", "--format=%(objectname)", "refs/remotes/"+remote+"/"+ref)
	if err != nil {
		return checkFailed("git for-each-ref refs/remotes/"+remote+"/"+ref, err, fmt.Sprintf("look up refs/remotes/%s/%s: %v", remote, ref, err))
	}
	if localBase != baseSHA || localRef != refSHA {
		if err := gitx.Fetch(ctx, root, remote); err != nil {
			return unknown("fetch "+remote, err)
		}
	}
	merged := false
	if exists {
		if merged, err = gitx.IsAncestor(ctx, root, refSHA, baseSHA); err != nil {
			return checkFailed("git merge-base --is-ancestor "+ref+" "+base, err, fmt.Sprintf(
				"%s was not published: check whether %s was merged into %s on %s: %v; run `mill sync` again", taskID, ref, base, remote, err))
		}
	}
	detect := o.DetectLanding
	if detect == nil {
		detect = func(ctx context.Context, parentID string) (string, string, error) {
			return ancestorLanding(ctx, o, parentID)
		}
	}
	method, commit, err := detect(ctx, parent)
	if err != nil {
		return checkFailed("merge detection for "+parent, err, fmt.Sprintf("%s was not published: merge detection for %s: %v; run `mill sync` again", taskID, parent, err))
	}
	if method == "" && merged {
		// A sync may have landed the parent after the task's stack was read: detection
		// reports nothing for a landed task, but its merge is in the base branch.
		pt, err := o.Store.GetTask(ctx, parent)
		if err != nil {
			return checkFailed("loading task "+parent, err, fmt.Sprintf("%s was not published: task %s cannot be loaded: %v; run `mill sync` again", taskID, parent, err))
		}
		if pt.Status == store.TaskLanded {
			res.State = ParentMergedLanded
			return nil
		}
	}
	switch {
	case method != "":
		res.State, res.Method, res.Commit = ParentMergedLanded, method, commit
	case !exists:
		res.State = ParentGone
	case merged:
		res.State = ParentMergedNotInBase
	default:
		res.State = ParentOpen
	}
	return nil
}

// ancestorLanding is the merge detection of a parent when Options.DetectLanding is nil: its
// published commit is in the remote base branch (a merge or a fast-forward).
func ancestorLanding(ctx context.Context, o Options, parentID string) (method, commit string, err error) {
	db, err := o.Store.GetBranch(ctx, parentID)
	if err != nil {
		return "", "", fmt.Errorf("the branch of %s cannot be loaded: %w", parentID, err)
	}
	if db.PublishedSHA == "" {
		return "", "", fmt.Errorf("task %s has no recorded published commit; publish it again with `mill review approve %s`", parentID, parentID)
	}
	upstream := "refs/remotes/" + o.Cfg.Remote + "/" + o.Cfg.BaseBranch
	in, err := gitx.IsAncestor(ctx, o.Paths.Root, db.PublishedSHA, upstream)
	if err != nil || !in {
		return "", "", err
	}
	commit, err = gitx.ContainingCommit(ctx, o.Paths.Root, upstream, db.PublishedSHA)
	if err != nil {
		return "", "", err
	}
	return methodAncestor, commit, nil
}

// guardParent runs ParentState before a publish with o.LandParent set. A parent whose review
// was merged is landed through LandParent and o is set up to publish into the base branch;
// retarget then says so. A task stacked on it through a parent with no net change is refused
// instead: it waits for that parent to land and for its own restack. A parent merged without its review reaching the base branch, or
// whose review branch is gone, stops the publish, as does a check that cannot be decided:
// nothing is pushed. A task whose stack cannot be decided is left to the publish, which
// reports why.
func guardParent(ctx context.Context, o Options) (Options, string, error) {
	if o.LandParent == nil {
		return o, "", nil
	}
	t, err := o.Store.GetTask(ctx, o.TaskID)
	if err != nil {
		return o, "", nil
	}
	br, err := o.Store.GetBranch(ctx, o.TaskID)
	if err != nil {
		return o, "", nil
	}
	// A task queued until its parent lands is checked as if stacked, so a merged parent is
	// landed and the task published onto the base branch.
	stacked := o.Cfg
	stacked.PublishStacked = true
	st, err := stackOf(ctx, o.Store, stacked, o.Paths.Root, t, br, o.baseTip)
	if err != nil {
		return o, "", nil
	}
	ps, err := parentStateOf(ctx, o, o.TaskID, st)
	if err != nil {
		return o, "", err
	}
	switch ps.State {
	case ParentMergedLanded:
		landed, err := landParent(ctx, o, ps.ParentID, ps.Ref)
		if err != nil {
			// Undecided: the merge may not be in the base branch yet. Nothing was pushed.
			return o, "", checkFailed("landing "+ps.ParentID, err, fmt.Sprintf("%s was not published: %v", o.TaskID, err))
		}
		if !landed {
			// Never publish into the merged parent's branch: the task waits for the parent.
			return o, "", &RefusedError{Rule: ruleParent, Parent: ps.ParentID, Wait: parentWait(store.WaitForLand, ps.ParentID), Msg: fmt.Sprintf(
				"its parent %s was merged into %s on %s (%s) but could not be recorded landed yet (it is busy); nothing was pushed, run `mill sync` again",
				ps.ParentID, o.Cfg.BaseBranch, o.Cfg.Remote, ps.Ref)}
		}
		if err := ontoEmptyParent(ctx, o, ps.ParentID); err != nil {
			return o, "", err
		}
		if o, err = ontoBase(ctx, o); err != nil {
			return o, "", err
		}
		return o, fmt.Sprintf("retargeted to %s: %s was merged", o.Cfg.BaseBranch, ps.Ref), nil
	case ParentMergedNotInBase, ParentGone:
		what := "deleted"
		if ps.State == ParentMergedNotInBase {
			what = "merged into " + o.Cfg.BaseBranch
		}
		return o, "", fmt.Errorf("%s was not published: %s, the review branch of its parent %s, was %s on %s, but the review of %s is not in %s, so there is no branch for the pull request of %s to target; find out what happened to the review of %s, then run `mill sync`",
			o.TaskID, ps.Ref, ps.ParentID, what, o.Cfg.Remote, ps.ParentID, o.Cfg.BaseBranch, o.TaskID, ps.ParentID)
	}
	return o, "", nil
}

// ontoEmptyParent refuses to publish the task into the base branch because landed, whose review
// branch it was stacked on, landed, when landed is not a dependency of the task itself: the
// task sits on the branch of a parent with no net change, which lands first.
func ontoEmptyParent(ctx context.Context, o Options, landed string) error {
	deps, err := o.Store.TaskDeps(ctx, o.TaskID)
	if err != nil {
		return err
	}
	if slices.Contains(deps, landed) {
		return nil
	}
	parent := ""
	for _, d := range deps {
		dt, err := o.Store.GetTask(ctx, d)
		if err != nil {
			return err
		}
		if dt.Status != store.TaskLanded {
			parent = d
			break
		}
	}
	w := moveWait(o.Cfg.BaseBranch)
	if parent == "" {
		w = parentWait("") // every dependency landed since the stack was read: none to name
	}
	return &RefusedError{Rule: ruleParent, Parent: parent, Wait: w, Msg: fmt.Sprintf(
		"%s has landed, but task %s is stacked on it through %s, which has no net change and lands next, and its branch is still based on that task's; run `mill sync` to move it onto %s first",
		landed, o.TaskID, parent, o.Cfg.BaseBranch)}
}
