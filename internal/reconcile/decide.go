package reconcile

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Snapshot is everything a pass decides on, read once at its start.
type Snapshot struct {
	Base    string // the base branch name, e.g. main
	BaseTip string // the commit of the remote base branch
	Remote  string // the remote the base and review branches live on
	Goals   []Goal // in the order the pass walks them
	Tasks   map[string]Task
}

// Goal is one goal of the snapshot: its tasks in plan order (parents first).
type Goal struct {
	ID    string
	Order []string
}

// Task is the state of one task in a Snapshot.
type Task struct {
	ID                 string
	Status             string
	RestackBlockedFrom string
	Approved           bool
	Deps               []string
	Branch             Branch
	// BaseInHead is true when the base tip is an ancestor of the branch head.
	BaseInHead bool
	// ParentInHead is true when the head of the task's single parent is an ancestor of the
	// branch head.
	ParentInHead bool
	// Conflicts are the files that conflict when the branch is merged with its target (the
	// base tip, or the parent's head for a stacked task); empty when it merges cleanly.
	Conflicts []string
	// Parents holds, per published parent, what the remote or the forge says of its review
	// branch. A published parent missing from it is ForgeUnknown.
	Parents map[string]ParentForge
	// StackedOn is the published task whose review branch a published task goes on because its
	// own parent is verified with no net change; "" for any other task.
	StackedOn string
	// ReviewMergedInto holds, per parent (or other task whose review branch it was published
	// onto), the review branch (published_ref) of that parent that contains the task's
	// published commit; parents whose review branch does not are missing.
	ReviewMergedInto map[string]string
	// PublishedOn is the parent commit of Branch.PublishedSHA, "" when it was never published.
	PublishedOn string
	// Merge is the merge detection of a published or verified task, and of a task of any other
	// status but landed and dropped that has a published commit.
	Merge Merge
	// AttemptRunning is true when the task is running and one of its attempts runs.
	AttemptRunning bool
	// PublishBlocked is the approved attempt of a task blocked because publishing it failed, 0
	// otherwise; PublishBlockCause is why publishing failed (store.PublishBlockBaseMoved), ""
	// when none was recorded.
	PublishBlocked    int
	PublishBlockCause string
}

// Branch is a task's branch row.
type Branch struct {
	Name         string
	Base         string
	BaseSHA      string
	HeadSHA      string
	GateSHA      string
	PublishedRef string
	PublishedSHA string
	// PublishedOnto is the branch the review was last published onto, "" when not recorded.
	PublishedOnto string
	FlakySHA      string // the head whose gate was flaky, "" when none was
}

// heldFlaky reports whether t, blocked as a restack is, is held at a head whose gate was flaky.
func heldFlaky(t Task) bool {
	return t.Status == store.TaskBlocked && t.RestackBlockedFrom != "" &&
		t.Branch.FlakySHA != "" && t.Branch.FlakySHA == t.Branch.HeadSHA
}

// Merge is how a task reached the base branch: Method is "" when it has not.
type Merge struct {
	Method string
	Commit string
}

// ParentForge is the state of a published parent's review branch.
type ParentForge int

const (
	ForgeUnknown ParentForge = iota // it could not be told
	ForgeOpen                       // the review branch is open
	ForgeMerged                     // the review branch was merged into the base branch
	ForgeGone                       // the review branch was deleted
)

func (f ParentForge) String() string {
	switch f {
	case ForgeOpen:
		return "open"
	case ForgeMerged:
		return "merged"
	case ForgeGone:
		return "gone"
	}
	return "unknown"
}

// Kind is what an Action does.
type Kind string

const (
	Land       Kind = "land"        // record the task landed
	Restack    Kind = "restack"     // rebase the branch onto Onto at OntoSHA, gate and re-publish it
	Gate       Kind = "gate"        // restore a restack-blocked task, re-run its gate and re-publish it
	Republish  Kind = "republish"   // push the published task again
	Block      Kind = "block"       // block the task with Reason
	WaitParent Kind = "wait-parent" // leave the task until its parent is done
	Skip       Kind = "skip"        // leave the task alone this pass, for Reason
	// RetryPublish queues the retry of a task whose publish was refused after the base moved.
	RetryPublish Kind = "retry-publish"
)

// Action is one decision of Decide.
type Action struct {
	TaskID  string
	Kind    Kind
	Onto    string // the branch a Restack or Gate targets
	OntoSHA string // the commit of Onto a Restack rebases onto
	Landed  bool   // a Restack moves the task off the branch of its landed parent
	// Conflicts are the files that conflict with Onto, for a Restack decided because the branch
	// conflicts with its target.
	Conflicts []string
	Reason    string
	Expect    Expect
	// MergeMissing marks a Skip decided because the review branch of parent MergeMissing was
	// merged on the forge while its review is not in the fetched base: the sync fetches the base
	// again before it blocks the task (ParentReviewMissingReason).
	MergeMissing string
}

// Expect is the state an Action was decided on; the executor re-checks it before acting.
type Expect struct {
	Status  string
	HeadSHA string
	Parents []ParentExpect
}

// ParentExpect is the state of one parent an Action was decided on. Status is landed for a
// parent that lands in the same snapshot: its Land action runs first.
type ParentExpect struct {
	ID      string
	Status  string
	HeadSHA string
	Forge   ParentForge
}

// Decide returns the actions a pass takes on s: every Land first, then the other actions,
// each in plan order (goals in order, parents before children). Tasks that need nothing get
// no action. Decide is pure: it reads only s.
func Decide(s Snapshot) []Action {
	d := decider{s: s, landing: map[string]bool{}, kinds: map[string]Kind{}}
	order := d.order()
	var lands, rest []Action
	for _, id := range order {
		t := s.Tasks[id]
		if landable(t) {
			d.landing[id] = true
			d.kinds[id] = Land
			lands = append(lands, Action{TaskID: id, Kind: Land, Expect: d.expect(t),
				Reason: fmt.Sprintf("merged into %s in %s (%s)", s.Base, strx.ShortN(t.Merge.Commit, 7), t.Merge.Method)})
		}
	}
	for _, id := range order {
		if d.landing[id] {
			continue
		}
		a, ok := d.task(s.Tasks[id])
		if !ok {
			continue
		}
		d.kinds[id] = a.Kind
		rest = append(rest, a)
	}
	return append(lands, rest...)
}

type decider struct {
	s       Snapshot
	landing map[string]bool // tasks that get a Land action
	kinds   map[string]Kind // the action decided for each task so far
}

// order is the tasks of every goal in plan order, each once.
func (d *decider) order() []string {
	var out []string
	seen := map[string]bool{}
	for _, g := range d.s.Goals {
		for _, id := range g.Order {
			if _, ok := d.s.Tasks[id]; ok && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
	}
	return out
}

// landable reports whether t's merge detection says it reached the base branch and its status
// is one a sync lands: published, verified, or blocked, failed or pending after it was
// published. A running task that was published lands only while none of its attempts runs.
func landable(t Task) bool {
	if t.Merge.Method == "" {
		return false
	}
	if store.IsPublished(t.Status) {
		return true
	}
	switch t.Status {
	case store.TaskVerified:
		return true
	case store.TaskBlocked, store.TaskFailed, store.TaskPending:
		return t.Branch.PublishedSHA != ""
	case store.TaskRunning:
		return t.Branch.PublishedSHA != "" && !t.AttemptRunning
	}
	return false
}

// mergeChecked reports whether the merge detection runs on a task of status with a published
// commit published: published and verified tasks always, any other status but landed and
// dropped once it was published.
func mergeChecked(status, published string) bool {
	if store.IsPublished(status) {
		return true
	}
	switch status {
	case store.TaskVerified:
		return true
	case store.TaskLanded, store.TaskDropped:
		return false
	}
	return published != ""
}

// status is the status of task id once the Land actions of the snapshot ran.
func (d *decider) status(id string) string {
	if d.landing[id] {
		return store.TaskLanded
	}
	return d.s.Tasks[id].Status
}

// reviewDeps is t's dependencies and the task it is stacked on through an empty one.
func (t Task) reviewDeps() []string {
	if t.StackedOn == "" || slices.Contains(t.Deps, t.StackedOn) {
		return t.Deps
	}
	return append(slices.Clip(t.Deps), t.StackedOn)
}

func (d *decider) expect(t Task) Expect {
	e := Expect{Status: t.Status, HeadSHA: t.Branch.HeadSHA}
	for _, p := range t.reviewDeps() {
		pt := d.s.Tasks[p]
		e.Parents = append(e.Parents, ParentExpect{ID: p, Status: d.status(p), HeadSHA: pt.Branch.HeadSHA, Forge: t.Parents[p]})
	}
	return e
}

func (d *decider) action(t Task, k Kind, reason string) Action {
	return Action{TaskID: t.ID, Kind: k, Reason: reason, Expect: d.expect(t)}
}

// task decides the action of t, which does not land; ok is false when t needs none.
func (d *decider) task(t Task) (Action, bool) {
	blocked := t.Status == store.TaskBlocked && t.RestackBlockedFrom != ""
	if t.Status == store.TaskRunning {
		return d.running(t)
	}
	if t.Status == store.TaskBlocked && t.PublishBlocked > 0 {
		return d.retryPublish(t)
	}
	if t.Status != store.TaskVerified && !store.IsPublished(t.Status) && !blocked {
		return Action{}, false
	}
	for _, p := range t.Deps {
		if _, ok := d.s.Tasks[p]; !ok {
			return d.action(t, Skip, fmt.Sprintf("dependency %s is not in the snapshot; it cannot be told whether it is done", p)), true
		}
	}
	if t.Branch.HeadSHA == "" {
		return d.action(t, Skip, "no recorded head commit"), true
	}
	switch len(t.Deps) {
	case 0:
		return d.ontoBase(t, blocked)
	case 1:
	default:
		for _, p := range t.Deps {
			if w, ok := d.waitFor(t, p); ok {
				return w, true
			}
		}
		if d.allLanded(t.Deps) && t.Branch.Base == d.s.Base {
			// Every dependency landed and the branch no longer sits on one of theirs: its target
			// is the base branch, as for a task without dependencies.
			if a, ok := d.mergedIntoLanded(t); ok {
				return a, true
			}
			return d.ontoBase(t, blocked)
		}
		return d.action(t, Skip, "fan-in task: its restack is planned from all its dependencies"), true
	}

	p := t.Deps[0]
	pt := d.s.Tasks[p]
	if a, ok := d.mergedIntoLanded(t); ok {
		return a, true
	}
	if d.status(p) == store.TaskLanded {
		if t.Branch.Base == pt.Branch.Name {
			// Still on the landed parent's branch: move it onto the base branch, never onto
			// the parent's branch.
			a := d.action(t, Restack, fmt.Sprintf("its parent %s landed in %s", p, d.s.Base))
			a.Onto, a.OntoSHA, a.Landed = d.s.Base, d.s.BaseTip, true
			return a, true
		}
		return d.ontoBase(t, blocked)
	}
	if w, ok := d.waitFor(t, p); ok {
		return w, true
	}
	if k := d.kinds[p]; k == Restack || k == Gate || k == Block || k == Skip || k == WaitParent {
		// The parent's head or status changes (or may change) in this pass first.
		return d.action(t, WaitParent, fmt.Sprintf("dependency %s is due a %s in this pass; waiting for it", p, k)), true
	}
	if !t.ParentInHead {
		a := d.action(t, Restack, fmt.Sprintf("does not hold the head of its parent %s", p))
		a.Onto, a.OntoSHA = pt.Branch.Name, pt.Branch.HeadSHA
		return a, true
	}
	if blocked && heldFlaky(t) {
		return d.action(t, Skip, skipHeld), true
	}
	if blocked {
		a := d.action(t, Gate, fmt.Sprintf("blocked by a restack, but already holds the head of its parent %s", p))
		a.Onto = pt.Branch.Name
		return a, true
	}
	return d.republish(t, p)
}

// mergedIntoLanded returns a Block action when t, published or restack-blocked from published,
// has its review on the review branch of a task that already landed.
func (d *decider) mergedIntoLanded(t Task) (Action, bool) {
	if !store.IsPublished(t.Status) && !store.IsPublished(t.RestackBlockedFrom) {
		return Action{}, false
	}
	for _, on := range slices.Sorted(maps.Keys(t.ReviewMergedInto)) {
		if d.status(on) == store.TaskLanded {
			// Its review sits on a branch that already landed: restacking and pushing it
			// would publish changes the review already carried. Wait for a human.
			return d.action(t, Block, MergedIntoLandedParentReason(t.ID, t.ReviewMergedInto[on], d.s.Base)), true
		}
	}
	return Action{}, false
}

// allLanded reports whether every task of ids is landed once the snapshot's Land actions ran.
func (d *decider) allLanded(ids []string) bool {
	for _, id := range ids {
		if d.status(id) != store.TaskLanded {
			return false
		}
	}
	return true
}

// skipHeld is why a held task that holds its target is skipped.
const skipHeld = "its gate was flaky at this head"

// ontoBase decides a task whose target is the base branch: a restack-blocked task is restacked
// again (when it already holds the base tip it is only re-gated, or skipped when it is held), a
// conflicting one is restacked, and a branch that merges cleanly is left alone.
func (d *decider) ontoBase(t Task, blocked bool) (Action, bool) {
	var a Action
	switch {
	case t.BaseInHead && heldFlaky(t):
		return d.action(t, Skip, skipHeld), true
	case t.BaseInHead && blocked:
		a = d.action(t, Gate, fmt.Sprintf("blocked by a restack, but already holds %s", d.s.Base))
	case t.BaseInHead:
		return Action{}, false
	case blocked:
		a = d.action(t, Restack, fmt.Sprintf("blocked by a restack; restacking onto %s again", d.s.Base))
		a.OntoSHA = d.s.BaseTip
	case len(t.Conflicts) > 0:
		a = d.action(t, Restack, fmt.Sprintf("conflicts with %s in %s", d.s.Base, strings.Join(t.Conflicts, ", ")))
		a.OntoSHA = d.s.BaseTip
		a.Conflicts = t.Conflicts
	default:
		return Action{}, false
	}
	a.Onto = d.s.Base
	return a, true
}

// waitFor returns a WaitParent action when parent p of t is not done.
func (d *decider) waitFor(t Task, p string) (Action, bool) {
	st := d.status(p)
	if !store.Done(st) {
		return d.action(t, WaitParent, fmt.Sprintf("dependency %s is %s; waiting for it", p, st)), true
	}
	if st != store.TaskLanded && d.s.Tasks[p].Branch.HeadSHA == "" {
		return d.action(t, WaitParent, fmt.Sprintf("dependency %s has no recorded head commit; waiting for it", p)), true
	}
	return Action{}, false
}

// republish decides a task that holds its done, unlanded parent p's head: a published task
// whose published commit is not its head, or not stacked on the parent's published commit
// (after the parent's own re-publish in this pass), is re-published into the parent's review
// branch while that branch is open.
func (d *decider) republish(t Task, p string) (Action, bool) {
	if !store.IsPublished(t.Status) || t.Branch.PublishedSHA == "" {
		return Action{}, false
	}
	onto := d.s.Tasks[p].Branch.Name
	if t.StackedOn != "" {
		p = t.StackedOn // the review below its empty parent
	}
	pt := d.s.Tasks[p]
	parentPub := ""
	if store.IsPublished(pt.Status) {
		parentPub = pt.Branch.PublishedSHA
		if d.kinds[p] == Republish {
			parentPub = pt.Branch.HeadSHA
		}
	}
	changed := t.Branch.PublishedSHA != t.Branch.HeadSHA || (parentPub != "" && t.PublishedOn != parentPub)
	if !changed {
		return Action{}, false
	}
	if store.IsPublished(pt.Status) {
		switch f := t.Parents[p]; f {
		case ForgeOpen:
		case ForgeMerged:
			// The forge may report the merge before the fetched base has it: skip for this pass.
			a := d.action(t, Skip, fmt.Sprintf("parent merged on the forge but not yet in %s; skipped for this pass", d.s.Base))
			a.MergeMissing = p
			return a, true
		case ForgeGone:
			return d.action(t, Block, ParentReviewMissingReason(t.ID, p, pt.Branch.PublishedRef, "deleted", d.s.Remote, d.s.Base)), true
		default:
			return d.action(t, Skip, fmt.Sprintf("not re-published: whether %s, the review branch of its parent %s, is still open on %s cannot be told", pt.Branch.PublishedRef, p, d.s.Remote)), true
		}
	}
	a := d.action(t, Republish, fmt.Sprintf("its published commit %s is not its head %s on its parent %s", strx.ShortN(t.Branch.PublishedSHA, 7), strx.ShortN(t.Branch.HeadSHA, 7), p))
	a.Onto = onto
	return a, true
}

// ParentReviewMissingReason is the block reason of task id whose parent p's review branch ref
// was deleted, or merged into base (what), on remote while the review of p is not in base.
func ParentReviewMissingReason(id, p, ref, what, remote, base string) string {
	return fmt.Sprintf("sync: not re-published: %s, the review branch of its parent %s, was %s on %s, but the review of %s is not in %s, so there is no branch for the pull request of %s to target; find out what happened to the review of %s, then run `mill sync`",
		ref, p, what, remote, p, base, id, p)
}

// running decides a running task: one that still sits on the branch of a landed parent is
// skipped, its restack due once it finishes; any other gets no action.
func (d *decider) running(t Task) (Action, bool) {
	if len(t.Deps) != 1 {
		return Action{}, false
	}
	p := t.Deps[0]
	pt, ok := d.s.Tasks[p]
	if !ok || d.status(p) != store.TaskLanded || t.Branch.Base != pt.Branch.Name {
		return Action{}, false
	}
	return d.action(t, Skip, fmt.Sprintf("running on the branch of its landed parent %s; restacked once it finishes", p)), true
}

// retryPublish decides a task blocked because its publish was refused: one refused after the
// base moved is retried once every dependency landed (or it has none); any other gets no action.
func (d *decider) retryPublish(t Task) (Action, bool) {
	if t.PublishBlockCause != store.PublishBlockBaseMoved || !d.allLanded(t.Deps) {
		return Action{}, false
	}
	return d.action(t, RetryPublish, "its publish was refused after the base moved, and every dependency has landed"), true
}

// MergedIntoLandedParentReason is the block reason of task, whose review was merged into
// parentRef after that branch had already landed in base. It is the text of
// syncer.MergedIntoLandedParentReason.
func MergedIntoLandedParentReason(task, parentRef, base string) string {
	return fmt.Sprintf("the review of %s was merged into %s, which had already landed, so its changes are not in %s; open a pull request from %s into %s, merge it, then run `mill sync`",
		task, parentRef, base, parentRef, base)
}
