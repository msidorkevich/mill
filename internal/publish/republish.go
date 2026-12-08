package publish

import "context"

// RepublishOutcome is how a Republish ended.
type RepublishOutcome int

const (
	// Failed is a publish that failed with anything but a dependency refusal. It is the zero
	// value, so a result nothing classified never reads as a success.
	Failed RepublishOutcome = iota
	// WaitingForParent is a refusal by the dependency rule (ParentRefusal): nothing was
	// pushed and the task itself is fine.
	WaitingForParent
	// Published is a successful publish, or a task landed without one because it had no net
	// change (RepublishResult.Empty).
	Published
)

// RepublishResult is the classified result of a Republish.
type RepublishResult struct {
	Outcome RepublishOutcome
	Result  Result // what Publish returned; the publish itself only when Outcome is Published
	Err     error  // why, for Failed and WaitingForParent; nil when Published
	// Parent is set for WaitingForParent: the dependency waited for, "" when the refusal
	// names several.
	Parent string
	// Restack is set for WaitingForParent when it is a RestackRefusal: the task must be
	// restacked onto Parent first.
	Restack bool
	// Empty is set for Published when the task had no net change and was landed without a
	// review branch (MethodEmpty) instead of published.
	Empty bool
}

// Republish calls Publish and classifies how it ended. With Options.LandParent set, Publish
// first checks whether a stacked parent was merged (ParentState) and publishes into the base
// branch when it was; with a status hook configured too, a task whose publish hook failed on a
// merged parent is retargeted (see publishForgeParent). A non-nil step runs the publish, so
// that the caller serializes it. Republish logs and records nothing and prints no hook
// report: that is the caller's.
func Republish(ctx context.Context, po Options, step func(func())) RepublishResult {
	var pr Result
	var err error
	publishIt := func() { pr, err = publishForgeParent(ctx, po) }
	if step != nil {
		step(publishIt)
	} else {
		publishIt()
	}
	if parent, ok := ParentRefusal(err); ok {
		return RepublishResult{Outcome: WaitingForParent, Result: pr, Err: err, Parent: parent, Restack: RestackRefusal(err)}
	}
	if err != nil {
		return RepublishResult{Outcome: Failed, Result: pr, Err: err}
	}
	return RepublishResult{Outcome: Published, Result: pr, Empty: pr.Empty}
}
