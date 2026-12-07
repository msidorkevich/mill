package publish

import (
	"context"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
)

// publishForgeParent publishes the task as Publish does and, when o.LandParent is set and a
// status hook answers forge queries, guards a task stacked on review/<parent> against a parent
// the forge already merged:
//
//   - Before the publish, a parent whose review the forge reports merged is landed through
//     LandParent and the task is published into the base branch instead. A failing query
//     stops the publish: nothing is pushed.
//   - After a publish into review/<parent> whose hook failed, a parent whose review the forge
//     reports merged or closed, or whose branch is gone from the remote, is landed and the
//     task is published again into the base branch, so that its latest hook run is the one
//     on the base branch.
func publishForgeParent(ctx context.Context, o Options) (Result, error) {
	if o.LandParent == nil || !hook.ForgeQueries(o.Cfg) {
		return Publish(ctx, o)
	}
	runner := hook.Runner{Store: o.Store, Cfg: o.Cfg, Root: o.Paths.Root}
	retarget := ""
	if parentID, ref := stackedParent(ctx, o); parentID != "" {
		st, err := hook.QueryPRState(ctx, runner, ref)
		if err != nil {
			return Result{TaskID: o.TaskID, Remote: o.Cfg.Remote, Ref: ReviewRef(o.TaskID)},
				fmt.Errorf("check whether %s (the parent of %s) was merged: %w; nothing was published, publish %s again once the status hook answers %s",
					ref, o.TaskID, err, o.TaskID, hook.EventPRState)
		}
		if st.State == "merged" {
			landed, err := landParent(ctx, o, parentID, ref)
			if err != nil {
				return Result{TaskID: o.TaskID, Remote: o.Cfg.Remote, Ref: ReviewRef(o.TaskID)}, err
			}
			if landed {
				if o, err = ontoBase(ctx, o); err != nil {
					return Result{TaskID: o.TaskID, Remote: o.Cfg.Remote, Ref: ReviewRef(o.TaskID)}, err
				}
				retarget = fmt.Sprintf("retargeted to %s: %s was merged", o.Cfg.BaseBranch, ref)
			}
		}
	}
	res, err := Publish(ctx, o)
	if err != nil {
		return res, err
	}
	if retarget != "" {
		return withRetarget(res, retarget), nil
	}
	if !strings.HasPrefix(res.Onto, gitx.ReviewPrefix) || !hookFailed(res) {
		return res, nil
	}
	return retargetAfterHook(ctx, o, runner, res)
}

// retargetAfterHook handles a publish into review/<parent> whose hook failed: when the parent's
// review was merged or closed, or its branch is gone, the parent is landed and the task is
// published again into the base branch. Otherwise res is returned as it is, with any failure
// to decide added to its hook report.
func retargetAfterHook(ctx context.Context, o Options, runner hook.Runner, res Result) (Result, error) {
	ref := res.Onto
	parentID := strings.TrimPrefix(ref, gitx.ReviewPrefix)
	why := ""
	st, qerr := hook.QueryPRState(ctx, runner, ref)
	switch {
	case qerr != nil:
	case st.State == "merged":
		why = "was merged"
	case st.State == "closed":
		why = "was closed"
	}
	if why == "" {
		_, exists, err := gitx.RemoteBranchSHA(ctx, o.Paths.Root, o.Cfg.Remote, ref)
		switch {
		case err != nil:
			res.HookReport = append(res.HookReport, HookLine{Failed: true, Line: fmt.Sprintf(
				"%s: checking whether %s still exists on %s failed: %v; run `mill sync` so mill can check whether %s landed",
				o.TaskID, ref, o.Cfg.Remote, err, parentID)})
		case !exists:
			why = "was merged"
		}
	}
	if why == "" {
		if qerr != nil {
			res.HookReport = append(res.HookReport, HookLine{Failed: true, Line: fmt.Sprintf(
				"%s: could not tell whether %s was merged: %v", o.TaskID, ref, qerr)})
		}
		return res, nil
	}
	landed, err := landParent(ctx, o, parentID, ref)
	if err != nil {
		res.HookReport = append(res.HookReport, HookLine{Failed: true, Line: fmt.Sprintf("%s: %v", o.TaskID, err)})
		return res, nil
	}
	if !landed {
		res.HookReport = append(res.HookReport, HookLine{Failed: true, Line: fmt.Sprintf(
			"%s: %s %s but %s could not be landed yet, so %s stays published into it; run `mill sync`",
			o.TaskID, ref, why, parentID, o.TaskID)})
		return res, nil
	}
	o, err = ontoBase(ctx, o)
	if err != nil {
		return res, fmt.Errorf("%s is published into %s, which %s: %w", o.TaskID, ref, why, err)
	}
	if !res.Republish {
		// The failed hook was on_publish: no review exists yet, so it is opened again.
		o.hookEvent = hook.EventPublish
	}
	again, err := Publish(ctx, o)
	if err != nil {
		return again, fmt.Errorf("%s is published into %s, which %s, but publishing it again into %s failed: %w; run `mill sync` to restack it, then publish it again",
			o.TaskID, ref, why, o.Cfg.BaseBranch, err)
	}
	again.Republish = res.Republish
	return withRetarget(again, fmt.Sprintf("retargeted to %s: %s %s", o.Cfg.BaseBranch, ref, why)), nil
}

// stackedParent is the parent of a task stacked on review/<parent> and that branch; "" when
// the task is not stacked on a published parent. A task whose stack cannot be decided is left
// to Publish, which reports why.
func stackedParent(ctx context.Context, o Options) (parentID, ref string) {
	t, err := o.Store.GetTask(ctx, o.TaskID)
	if err != nil {
		return "", ""
	}
	br, err := o.Store.GetBranch(ctx, o.TaskID)
	if err != nil {
		return "", ""
	}
	st, err := stackOf(ctx, o.Store, o.Cfg, o.Paths.Root, t, br, "")
	if err != nil || !strings.HasPrefix(st.onto, gitx.ReviewPrefix) {
		return "", ""
	}
	return strings.TrimPrefix(st.onto, gitx.ReviewPrefix), st.onto
}

// landParent calls o.LandParent for the parent whose review branch ref the forge reported
// done.
func landParent(ctx context.Context, o Options, parentID, ref string) (bool, error) {
	landed, err := o.LandParent(ctx, parentID)
	if err != nil {
		return false, fmt.Errorf("the forge reports %s merged but landing %s failed: %w; run `mill sync` to land it, then publish %s again",
			ref, parentID, err, o.TaskID)
	}
	return landed, nil
}

// ontoBase sets o up to publish a task whose parent landed into the base branch: the base
// branch's tip on the remote is the commit a task still based on its parent's branch goes on.
func ontoBase(ctx context.Context, o Options) (Options, error) {
	root, remote, base := o.Paths.Root, o.Cfg.Remote, o.Cfg.BaseBranch
	if err := gitx.Fetch(ctx, root, remote); err != nil {
		return o, fmt.Errorf("fetch %s to publish %s into %s: %w", remote, o.TaskID, base, err)
	}
	tip, err := gitx.RevParse(ctx, root, "refs/remotes/"+remote+"/"+base)
	if err != nil {
		return o, fmt.Errorf("remote %s has no branch %s to publish %s into; push %s to %s first", remote, base, o.TaskID, base, remote)
	}
	o.baseTip = tip
	return o, nil
}

// hookFailed reports whether the hook run of a publish reported a failure.
func hookFailed(res Result) bool {
	for _, l := range res.HookReport {
		if l.Failed {
			return true
		}
	}
	return false
}

// withRetarget records the retarget in res and puts it first in its report.
func withRetarget(res Result, retarget string) Result {
	res.Retarget = retarget
	res.HookReport = append([]HookLine{{Line: res.TaskID + ": " + retarget}}, res.HookReport...)
	return res
}
