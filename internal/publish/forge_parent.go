package publish

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/strx"
)

// publishForgeParent publishes the task as Publish does, which with o.LandParent set checks a
// task stacked on review/<parent> against a parent whose review was merged before the push
// (ParentState). When a status hook answers forge queries, a publish into review/<parent>
// whose hook failed is checked again: a parent whose review the forge reports merged or
// closed, or whose branch is gone from the remote, is landed and the task is published again
// into the base branch, so that its latest hook run is the one on the base branch.
func publishForgeParent(ctx context.Context, o Options) (Result, error) {
	res, err := Publish(ctx, o)
	if err != nil || res.Retarget != "" || o.LandParent == nil || !hook.ForgeQueries(o.Cfg) {
		return res, err
	}
	if !strings.HasPrefix(res.Onto, gitx.ReviewPrefix) || !hookFailed(res) {
		return res, nil
	}
	return retargetAfterHook(ctx, o, res)
}

// retargetAfterHook handles a publish into review/<parent> whose hook failed: when the parent's
// review was merged or closed, or its branch is gone, the parent is landed and the task is
// published again into the base branch. Otherwise res is returned as it is, with any failure
// to decide, or to publish again, added to its hook report. The error is always nil: the task
// is published, and its callers block a task whose publish fails.
func retargetAfterHook(ctx context.Context, o Options, res Result) (Result, error) {
	ref := res.Onto
	parentID := strings.TrimPrefix(ref, gitx.ReviewPrefix)
	ps, err := ParentState(ctx, o, o.TaskID)
	if err != nil {
		// The task is already published into ref: the cause is reported, not the check's
		// pre-push message, which says nothing was pushed.
		cause := err.Error()
		var ce *ParentCheckError
		if errors.As(err, &ce) {
			cause = fmt.Sprintf("%s failed: %v", ce.Check, ce.Err)
		}
		res.HookReport = append(res.HookReport, HookLine{Failed: true, Line: fmt.Sprintf(
			"%s: could not tell whether %s was merged: %s; run `mill sync` so mill can check whether %s landed", o.TaskID, ref, cause, parentID)})
		return res, nil
	}
	why := ""
	switch {
	case ps.State == ParentNone || ps.Ref != ref:
		return res, nil
	case ps.Forge == "closed" && ps.State == ParentOpen:
		why = "was closed"
	case ps.State != ParentOpen:
		why = "was merged"
	}
	if why == "" {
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
	if err := ontoEmptyParent(ctx, o, parentID); err != nil {
		return retargetFailed(ctx, o, res, Result{}, why, err), nil
	}
	o, err = ontoBase(ctx, o)
	if err != nil {
		return retargetFailed(ctx, o, res, Result{}, why, err), nil
	}
	if !res.Republish {
		// The failed hook was on_publish: no review exists yet, so it is opened again.
		o.hookEvent = hook.EventPublish
	}
	again, err := publishOnce(ctx, o)
	if err != nil {
		return retargetFailed(ctx, o, res, again, why, err), nil
	}
	again.Republish = res.Republish
	return withRetarget(again, fmt.Sprintf("retargeted to %s: %s %s", o.Cfg.BaseBranch, ref, why)), nil
}

// retargetFailed is the result of a publish first into review/<parent> whose publish into the
// base branch, again, failed with err: what the store records as published, with the failure
// added to its hook report. why says what happened to the parent's review.
func retargetFailed(ctx context.Context, o Options, first, again Result, why string, err error) Result {
	res := first
	if again.SHA != "" {
		// It was pushed and recording it failed. The read decides what res describes even when
		// ctx was cancelled.
		br, berr := o.Store.GetBranch(context.WithoutCancel(ctx), o.TaskID)
		switch {
		case berr != nil:
			err = errors.Join(err, fmt.Errorf("read what is recorded as published: %w", berr))
		case br.PublishedSHA == again.SHA:
			res.SHA, res.Parent, res.Onto = again.SHA, again.Parent, br.PublishedOnto
		}
	}
	res.HookReport = append(res.HookReport, HookLine{Failed: true, Line: fmt.Sprintf(
		"%s: %s %s but publishing %s again into %s failed: %v; it stays published at %s, and the next `mill sync` or keeper pass restacks and re-publishes it",
		o.TaskID, first.Onto, why, o.TaskID, o.Cfg.BaseBranch, err, strx.Short(res.SHA))})
	return res
}

// landParent calls o.LandParent for the parent whose review branch ref was found merged.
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
