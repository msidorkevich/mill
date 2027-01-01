// Package publish turns a verified task into one squashed commit pushed to review/<task> on the
// configured remote (RV4–RV6). It is shared by `mill review approve` and the keeper's sync.
//
// The caller holds the run lock. Every refusal names the RV5 rule that failed.
package publish

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/flakyfix"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/sysload"
)

// Options configure one publish.
type Options struct {
	Store *store.Store
	Cfg   config.Config
	// Config, when set, gives the current config; the gate's load wait reads gate_max_load and
	// gate_load_wait from it on each poll, so a change to the config applies to a wait in
	// progress. Nil means the func of the context (WithConfig), or else Cfg.
	Config func() config.Config
	Paths  project.Paths
	Host   host.Host // runs the gate when it must be re-run; nil means host.NewExec()
	TaskID string
	Out    io.Writer // progress lines (a reused gate, a wait for a gate slot); nil discards
	// MaxParallelGates bounds the gates running at the same time across every mill process
	// on this database; zero means Cfg.MaxParallelGates (and 1 when that is unset too).
	MaxParallelGates int
	// GateSlotPoll is how often a gate waiting for a slot checks again; zero means
	// DefaultGateSlotPoll.
	GateSlotPoll time.Duration
	// GateActivity, when set, is told what a gate that must run is doing: "waiting for gate"
	// before it waits for a gate slot, "gate" once it holds one. A reused gate tells it
	// nothing. An error stops the gate and is returned as it is.
	GateActivity func(step string) error
	// LoadProbe reads the machine load the gate waits on (gate_max_load, gate_load_wait) and
	// records in its log; nil means sysload.System().
	LoadProbe sysload.Probe
	// LoadPoll is how often a gate waiting for the load to drop reads it again; zero means
	// DefaultLoadPoll.
	LoadPoll time.Duration
	// SkipGate publishes a head the gate did not pass at without re-running it: the review's
	// CI checks it instead (restack_gate = "ci"). gate_sha is left unchanged.
	SkipGate bool
	// Renew pushes a published task again when nothing changed: a commit of the same tree and
	// parent as its published one, with a different id (see renewedCommit). A task that is
	// not published is refused.
	Renew bool
	// LandParent, when set, lands the stacked parent parentID in mill (after its review was
	// merged) and reports whether it did. Publish and Republish then check the
	// parent of a task stacked on review/<parent> before every push (ParentState) and
	// publish into the base branch when its review was merged. nil turns the check off.
	LandParent func(ctx context.Context, parentID string) (landed bool, err error)
	// DetectLanding, when set, is the merge detection ParentState runs on the published
	// commit of the stacked parent parentID: how it reached the remote base branch and the
	// base-branch commit that brought it there, both "" when it has not. nil means the
	// published commit must be an ancestor of the base branch.
	DetectLanding func(ctx context.Context, parentID string) (method, commit string, err error)
	// PushRetry sets how a push the forge refuses for a transient reason is tried again; zero
	// values use the defaults.
	PushRetry PushRetry

	// baseTip, when set, is the commit of the base branch a task whose parent landed is
	// published onto while its branch is still based on the parent's branch.
	baseTip string
	// hookEvent, when set, is the hook event run after the push instead of the one the
	// task's status decides.
	hookEvent string
}

// DefaultGateSlotPoll is how often a gate waiting for a slot checks again when
// Options.GateSlotPoll is zero.
const DefaultGateSlotPoll = 100 * time.Millisecond

// DefaultLoadPoll is how often a gate waiting for the load to drop reads it again when
// Options.LoadPoll is zero. A variable only so tests can poll in milliseconds.
var DefaultLoadPoll = 15 * time.Second

// LoadWaitSystem is the probe of a gate whose Options.LoadProbe (or keeper.Options.LoadProbe)
// is nil: the machine's load, sysload.System(). Tests replace it with an idle
// sysload.Fake so that no gate waits on the load of the machine running them.
var LoadWaitSystem = sysload.System

// Result is what was published.
type Result struct {
	TaskID    string `json:"task_id"`
	Remote    string `json:"remote"`
	Ref       string `json:"ref"`       // review/<id>
	SHA       string `json:"sha"`       // the pushed commit
	Parent    string `json:"parent"`    // its parent commit
	Onto      string `json:"onto"`      // the branch a PR should target: review/<parent> or the base branch
	Republish bool   `json:"republish"` // the task was already published
	// Empty is set when the task had no net change against its parent: it was landed
	// (MethodEmpty) without a commit, a push or a hook run, and SHA is "".
	Empty     bool         `json:"empty"`
	GateRerun *gate.Result `json:"gate_rerun"` // set when the gate was re-run at the head
	// HookReport is what the on_publish/on_update hook run reports. Publish writes none of
	// it: the caller prints it with PrintHookReport after its own line for the task.
	HookReport []HookLine `json:"hook_report,omitempty"`
	// PRURL is the PR link that the on_publish/on_update hook printed when it succeeded.
	PRURL string `json:"pr_url,omitempty"`
	// Retarget is set when the task was published into the base branch instead of
	// review/<parent> because the forge reported the parent merged: "retargeted to <base>:
	// <parent branch> was merged".
	Retarget string `json:"retarget,omitempty"`
}

// HookLine is one line of a hook report, without its trailing newline.
type HookLine struct {
	Line   string `json:"line"`
	Failed bool   `json:"failed"` // a failure report, for stderr
}

// PrintHookReport writes the hook report of r: success lines to out, failure lines to
// stderr. A nil writer drops its lines.
func PrintHookReport(out, stderr io.Writer, r Result) {
	for _, l := range r.HookReport {
		w := out
		if l.Failed {
			w = stderr
		}
		if w != nil {
			fmt.Fprintln(w, l.Line)
		}
	}
}

// RefusedError is a publish that a RV5 rule does not allow. Nothing was pushed.
type RefusedError struct {
	Rule   string // short name of the rule
	Msg    string
	Parent string // for the dependency rule: the parent that must be published first, if one
	// Restack is set for the dependency rule when the parent is published but the task's
	// branch does not hold its head: the task must be restacked onto the parent first.
	Restack bool
	// RestackParent is set for the dependency rule when the parent is published on a review
	// branch that lacks the landed commit of another dependency of the task: the parent must
	// be restacked onto the base branch and published again before the task publishes.
	RestackParent bool
	// PublishedSHA is set when the task is refused only because it is already published, at
	// this commit, with no new changes.
	PublishedSHA string
	// Held is set when the gate was flaky: the publish held the task for it (see FlakyHeld).
	Held *FlakyGateError
	// BaseConflict is set when the task's branch conflicts with the base branch: which branch
	// conflicts with what, and in which files (see BaseConflict).
	BaseConflict string
	// Wait is set for the dependency rule: what the task waits on until it can publish.
	Wait store.Wait
}

func (e *RefusedError) Error() string { return fmt.Sprintf("refused (%s): %s", e.Rule, e.Msg) }

// BranchDeletedError is a re-publish whose push failed and whose review branch is no longer on
// the remote. Nothing was pushed.
type BranchDeletedError struct {
	Ref          string // the review branch, review/<task>
	Remote       string
	PublishedSHA string // the commit mill last pushed to Ref
}

func (e *BranchDeletedError) Error() string {
	return fmt.Sprintf("the remote branch %s on %s was deleted (probably because its review was merged), so %s was not re-published; run `mill sync` so mill can check whether the review landed",
		e.Ref, e.Remote, strings.TrimPrefix(e.Ref, gitx.ReviewPrefix))
}

// ParentRefusal reports whether err is a refusal by the dependency rule: the task itself is
// fine but its parent is not published (or not in a state the task can be stacked on). parent
// is the dependency to publish first, "" when the refusal names several.
func ParentRefusal(err error) (parent string, ok bool) {
	var re *RefusedError
	if errors.As(err, &re) && re.Rule == ruleParent {
		return re.Parent, true
	}
	return "", false
}

// RestackRefusal reports whether err is a refusal by the dependency rule because the task's
// branch does not hold its published parent's head: a restack, not a publish of the parent,
// lets it publish.
func RestackRefusal(err error) bool {
	var re *RefusedError
	return errors.As(err, &re) && re.Rule == ruleParent && re.Restack
}

// RestackParentRefusal reports whether err is a refusal by the dependency rule because the
// task's published parent lacks the landed commit of another dependency: parent must be
// restacked onto the base branch and published again, then the task publishes.
func RestackParentRefusal(err error) (parent string, ok bool) {
	var re *RefusedError
	if errors.As(err, &re) && re.Rule == ruleParent && re.RestackParent {
		return re.Parent, true
	}
	return "", false
}

// AlreadyPublished reports whether err is a refusal because the task is already published
// with no new changes. sha is the published commit.
func AlreadyPublished(err error) (sha string, ok bool) {
	var re *RefusedError
	if errors.As(err, &re) && re.PublishedSHA != "" {
		return re.PublishedSHA, true
	}
	return "", false
}

const (
	ruleStatus   = "the task must be verified"
	ruleGate     = "the gate must be green at the current head"
	ruleConflict = "must not conflict with the base"
	ruleParent   = "dependencies must be published or landed"
	ruleRemote   = "a configured remote is required"
	ruleOwnPaths = "the published commit must change only the task's own paths"
)

func refuse(rule, format string, a ...any) error {
	return &RefusedError{Rule: rule, Msg: fmt.Sprintf(format, a...)}
}

// parentWait is the wait for step (one of the store.WaitFor* steps) of the dependencies parents.
func parentWait(step string, parents ...string) store.Wait {
	return store.Wait{Kind: store.WaitParent, For: step, Tasks: parents}
}

// moveWait is the wait of a task that only the next sync moves on, onto the branch base. It
// names no task: no publish or landing of a dependency ends it.
func moveWait(base string) store.Wait {
	return store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: base}
}

// MethodEmpty is the task-landed method of a task landed by Publish because its squashed tree
// equals its parent's: it had no net change, so there is nothing to review.
const MethodEmpty = "empty"

// ReviewRef is the remote branch a task is published to.
func ReviewRef(taskID string) string { return gitx.ReviewPrefix + taskID }

// stack is where a task sits: the commit its squash goes on and what that commit is.
type stack struct {
	parentSHA  string // parent of the published commit
	onto       string // review/<parent> or the base branch
	conflictTo string // the ref the task must merge cleanly into
	desc       string // "on review/<parent>" or "on <base> @<short>"
	parentTask string // the unlanded parent whose review branch it is published on, if one
}

// Publish checks the RV5 rules for the task and, if they all hold, pushes one squashed commit
// to review/<id> on the configured remote and records the task as published. With
// o.LandParent set, the parent a task is stacked on is checked first (ParentState): a parent
// whose review was merged is landed and the task is published into the base branch instead
// (Result.Retarget says so); a parent merged without its review reaching the base branch, or
// whose review branch is gone, or a check that cannot be decided, stops the publish before
// anything is pushed.
func Publish(ctx context.Context, o Options) (Result, error) {
	o, retarget, err := guardParent(ctx, o)
	if err != nil {
		return Result{TaskID: o.TaskID, Remote: o.Cfg.Remote, Ref: ReviewRef(o.TaskID)}, err
	}
	res, err := publishOnce(ctx, o)
	if err != nil || retarget == "" {
		return res, err
	}
	return withRetarget(res, retarget), nil
}

// publishOnce is Publish without the check of the stacked parent.
func publishOnce(ctx context.Context, o Options) (Result, error) {
	s, cfg, root, id := o.Store, o.Cfg, o.Paths.Root, o.TaskID
	res := Result{TaskID: id, Remote: cfg.Remote, Ref: ReviewRef(id)}

	t, err := s.GetTask(ctx, id)
	if err != nil {
		return res, err
	}
	switch {
	case t.Status == store.TaskVerified:
	case store.IsPublished(t.Status):
		res.Republish = true
	default:
		return res, refuse(ruleStatus, "task %s is %s: only a verified task (or a published one with new changes) can be published", id, t.Status)
	}
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		return res, fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	if br.HeadSHA == "" {
		return res, fmt.Errorf("task %s has no recorded head commit; run `mill task show %s`", id, id)
	}
	if err := checkRenew(o, t, br); err != nil {
		return res, err
	}

	// The remote must exist in git before anything is fetched or pushed.
	if cfg.Remote == "" {
		return res, refuse(ruleRemote, "no remote is set; set `remote` in %s", o.Paths.Config)
	}
	if _, err := gitx.RemoteURL(ctx, root, cfg.Remote); err != nil {
		if !gitx.NoSuchRemote(err) {
			return res, fmt.Errorf("read remote %q: %w; fix the cause and run again", cfg.Remote, err)
		}
		return res, refuse(ruleRemote, "remote %q is not configured in git; add it with `git remote add %s <url>` or set `remote` in %s to an existing remote",
			cfg.Remote, cfg.Remote, o.Paths.Config)
	}

	// What mill recorded must be what git has, or the gate and the squash would describe
	// different code.
	tip, err := gitx.RevParse(ctx, root, br.Name)
	if err != nil {
		return res, fmt.Errorf("branch %s of task %s is missing from git: %w", br.Name, id, err)
	}
	if tip != br.HeadSHA {
		return res, fmt.Errorf("branch %s is at %s but mill recorded head %s; send the task back with `mill review changes %s` so mill records its commits",
			br.Name, strx.Short(tip), strx.Short(br.HeadSHA), id)
	}

	// The remote is fetched before the stack is chosen, so a parent commit on the base
	// branch is the remote's current tip and not the one fetched last.
	if err := gitx.Fetch(ctx, root, cfg.Remote); err != nil {
		return res, fmt.Errorf("fetch %s: %w; check the remote and network, then publish again", cfg.Remote, err)
	}
	baseTip, err := freshBaseTip(ctx, root, cfg, o.baseTip)
	if err != nil {
		return res, err
	}
	st, err := stackOf(ctx, s, cfg, root, t, br, baseTip)
	if err != nil {
		return res, err
	}

	// No conflict with the base, checked against the remote's current state.
	if err := checkConflicts(ctx, root, cfg, id, br, st); err != nil {
		return res, err
	}

	// A task with no net change lands as empty without its gate: there is no code to gate.
	tree, empty, err := netChange(ctx, root, cfg, id, br, st)
	if err != nil {
		return res, err
	}
	if empty && !res.Republish {
		if err := emptyWaits(ctx, s, id, st); err != nil {
			return res, err
		}
		return landEmpty(ctx, o, t, st, res)
	}

	// Gate green at the current head.
	if br.GateSHA != br.HeadSHA && !o.SkipGate {
		g, err := GateAtHead(ctx, o, t, br, "publish")
		var flaky *FlakyGateError
		if errors.As(err, &flaky) {
			// A task published before gets that status back, also when a fixer left it
			// verified: re-publishing it is what was asked for.
			from := t.Status
			if br.PublishedSHA != "" && !store.IsPublished(from) {
				from = store.TaskPublished
			}
			if err := flaky.Hold(ctx, s, from); err != nil {
				return res, err
			}
			return res, &RefusedError{Rule: ruleGate, Held: flaky,
				Msg: fmt.Sprintf("task %s is blocked by a flaky gate at %s: %s", id, strx.Short(br.HeadSHA), flaky.Reason)}
		}
		if err != nil {
			return res, err
		}
		res.GateRerun = &g
		if !g.Passed {
			return res, refuse(ruleGate, "the gate was re-run at %s and failed:\n%s", strx.Short(br.HeadSHA), failedCmds(g))
		}
		br.GateSHA = br.HeadSHA
		if err := s.SetBranchGate(ctx, br.TaskID, br.GateSHA); err != nil {
			return res, fmt.Errorf("record the gate result at %s: %w", strx.Short(br.HeadSHA), err)
		}
		// The gate left its own step on the claim of a task being moved: the push is next.
		if err := s.AdvanceMovePhase(ctx, id, store.MovePhaseRepublishing, ""); err != nil {
			return res, fmt.Errorf("%s: record move phase %q on its claim: %w", id, store.MovePhaseRepublishing, err)
		}
	}

	renew := false
	if res.Republish && br.PublishedSHA != "" {
		// A published commit that cannot be read here (not fetched, or collected) is not
		// refused as unchanged: publishing again is how it is replaced, and the push's lease
		// still guards the remote branch.
		// A renew pushes the unchanged commit again with a new id (renewedCommit).
		same, err := publishedMatches(ctx, root, id, br, tree, st.parentSHA)
		renew = err == nil && same && o.Renew
		if err == nil && same && !renew {
			return res, &RefusedError{Rule: ruleStatus, PublishedSHA: br.PublishedSHA,
				Msg: fmt.Sprintf("task %s is already published at %s with no new changes; nothing to publish", id, strx.Short(br.PublishedSHA))}
		}
	}

	msg, err := message(ctx, s, cfg, root, t, br, st)
	if err != nil {
		return res, err
	}
	prevOnto := br.PublishedOnto
	var sha string
	if renew {
		sha, err = renewedCommit(ctx, root, id, tree, st.parentSHA, msg, br.PublishedSHA)
	} else if sha, err = gitx.CommitTree(ctx, root, tree, st.parentSHA, msg); err != nil {
		err = fmt.Errorf("create the squashed commit: %w", err)
	}
	if err != nil {
		return res, err
	}
	pushed, err := renewPush(ctx, o, t, br, st, tree, sha)
	if err != nil {
		if paths, ok := gitx.WorkflowPermissionRefusal(err); ok {
			return res, &WorkflowPermissionError{TaskID: id, Ref: res.Ref, Remote: cfg.Remote, SHA: sha, Base: cfg.BaseBranch, Paths: paths}
		}
		lease := "it must not exist yet"
		if br.PublishedSHA != "" {
			lease = "it must still be at " + strx.Short(br.PublishedSHA)
		}
		pushErr := fmt.Errorf("push %s to %s (%s): %w; if someone else moved the branch, fetch and inspect it before publishing again",
			res.Ref, cfg.Remote, lease, err)
		if br.PublishedSHA == "" {
			return res, pushErr
		}
		_, exists, lookupErr := gitx.RemoteBranchSHA(ctx, root, cfg.Remote, res.Ref)
		if lookupErr != nil {
			return res, errors.Join(pushErr, fmt.Errorf("checking whether %s still exists on %s failed: %w", res.Ref, cfg.Remote, lookupErr))
		}
		if !exists {
			return res, &BranchDeletedError{Ref: res.Ref, Remote: cfg.Remote, PublishedSHA: br.PublishedSHA}
		}
		return res, pushErr
	}
	sha = pushed
	res.SHA, res.Parent, res.Onto = sha, st.parentSHA, st.onto

	// The commit is on the remote: an interrupt no longer stops recording it.
	rec := context.WithoutCancel(ctx)
	br.PublishedRef, br.PublishedSHA = res.Ref, sha
	if err := s.SetBranchPublished(rec, br.TaskID, br.PublishedRef, br.PublishedSHA); err != nil {
		return res, fmt.Errorf("pushed %s to %s/%s but recording it failed: %w", strx.Short(sha), cfg.Remote, res.Ref, err)
	}
	if err := s.SetTaskStatus(rec, id, store.TaskPublished, "", ""); err != nil {
		return res, fmt.Errorf("pushed %s to %s/%s but recording it failed: %w", strx.Short(sha), cfg.Remote, res.Ref, err)
	}
	if err := s.RecordTaskPublished(rec, t.GoalID, id,
		store.TaskPublishedData{SHA: sha, Parent: st.parentSHA, Remote: cfg.Remote, Ref: res.Ref, Onto: st.onto}); err != nil {
		return res, fmt.Errorf("pushed %s to %s/%s but recording the event failed: %w", strx.Short(sha), cfg.Remote, res.Ref, err)
	}
	event, previousBase := hook.EventPublish, ""
	if res.Republish {
		event = hook.EventUpdate
		if prevOnto != "" && prevOnto != st.onto {
			previousBase = prevOnto
		}
	}
	if o.hookEvent != "" && o.hookEvent != event {
		event, previousBase = o.hookEvent, ""
	}
	res.HookReport, res.PRURL = runHook(ctx, o, t.GoalID, event, previousBase)
	return res, nil
}

// checkConflicts refuses a publish of task id that conflicts with what it goes on. A branch
// based on the commit it is published onto must merge cleanly into st.conflictTo (the remote's
// current base branch when that is empty). A branch that is not, such as one still holding
// mill's local squash of a landed parent, would conflict with the parent's own change there:
// only its own change is checked, applied onto that commit as ownTree publishes it.
func checkConflicts(ctx context.Context, root string, cfg config.Config, id string, br store.Branch, st stack) error {
	based, err := gitx.IsAncestor(ctx, root, st.parentSHA, br.HeadSHA)
	if err != nil {
		return fmt.Errorf("check that %s is based on %s (%s): %w", br.Name, st.onto, strx.Short(st.parentSHA), err)
	}
	if !based {
		_, _, err := ownChange(ctx, root, id, br, st)
		return err
	}
	conflictTo := st.conflictTo
	if conflictTo == "" {
		conflictTo = cfg.Remote + "/" + cfg.BaseBranch
		if _, err := gitx.RevParse(ctx, root, "refs/remotes/"+conflictTo); err != nil {
			return fmt.Errorf("remote %s has no branch %s, so the conflict check cannot run; push %s to %s first",
				cfg.Remote, cfg.BaseBranch, cfg.BaseBranch, cfg.Remote)
		}
	}
	files, err := gitx.MergeConflicts(ctx, root, conflictTo, br.HeadSHA)
	if err != nil {
		return fmt.Errorf("conflict check of %s against %s: %w", br.Name, conflictTo, err)
	}
	if len(files) == 0 {
		return nil
	}
	// A verified task is refused by review changes only after it is sent back, so the hint
	// names that step first, then the rebase, then the run that gets it verified again.
	goalID, _ := store.SplitTaskID(id)
	next := "mill task run --file <file> --retry"
	if goalID != "" {
		next = "mill run " + goalID
	}
	what := fmt.Sprintf("%s conflicts with %s in %s", br.Name, conflictTo, strings.Join(files, ", "))
	re := &RefusedError{Rule: ruleConflict,
		Msg: fmt.Sprintf("%s; send it back with `mill review changes %s -m \"<why>\"`, then run `mill task rebase %s`, then `%s`", what, id, id, next)}
	if st.conflictTo == "" { // the base branch, not a parent's
		re.BaseConflict = what
	}
	return re
}

// netChange builds the published tree of task id (ownTree) and reports whether it is empty:
// the tree equals the one of the commit it goes on, so the task has no net change.
func netChange(ctx context.Context, root string, cfg config.Config, id string, br store.Branch, st stack) (tree string, empty bool, err error) {
	if tree, err = ownTree(ctx, root, cfg, id, br, st); err != nil {
		return "", false, err
	}
	parentTree, err := gitx.TreeOf(ctx, root, st.parentSHA)
	if err != nil {
		return "", false, fmt.Errorf("read the tree of %s (%s) to check %s for a net change: %w", st.onto, strx.Short(st.parentSHA), id, err)
	}
	return tree, parentTree == tree, nil
}

// emptyWaits refuses the landing of task id, which has no net change, while one of its
// dependencies has not landed: its children would take the dependency for landed and lose the
// commits of the review they are stacked on.
func emptyWaits(ctx context.Context, s *store.Store, id string, st stack) error {
	deps, err := s.TaskDeps(ctx, id)
	if err != nil {
		return err
	}
	for _, d := range deps {
		dt, err := s.GetTask(ctx, d)
		if err != nil {
			return err
		}
		if dt.Status != store.TaskLanded {
			w := parentWait(store.WaitForLand, d)
			w.Detail = store.WaitDetailNoNetChange
			return &RefusedError{Rule: ruleParent, Parent: d, Wait: w, Msg: fmt.Sprintf("%s has no net change against %s; it lands when %s lands", id, st.onto, d)}
		}
	}
	return nil
}

// landEmpty records a verified task with no net change against its parent as landed
// (MethodEmpty): nothing is committed or pushed and no hook runs.
func landEmpty(ctx context.Context, o Options, t store.Task, st stack, res Result) (Result, error) {
	s, id := o.Store, t.ID
	if err := s.SetTaskStatus(ctx, id, store.TaskLanded, "", ""); err != nil {
		return res, fmt.Errorf("%s has no net change against %s but recording it as landed failed: %w", id, st.onto, err)
	}
	if _, err := s.AppendEvent(ctx, "task-landed", t.GoalID, id,
		map[string]string{"method": MethodEmpty, "commit": st.parentSHA, "onto": st.onto}); err != nil {
		return res, fmt.Errorf("%s was landed as empty but recording the event failed: %w", id, err)
	}
	if o.Out != nil {
		fmt.Fprintf(o.Out, "%s: no net change against %s (%s); landed without a review branch (empty)\n", id, st.onto, strx.Short(st.parentSHA))
	}
	res.Empty, res.Parent, res.Onto = true, st.parentSHA, st.onto
	return res, nil
}

// runHook runs the on_<event> hook for the published task and returns its report. A
// failure is reported and never changes the publish: the task is already pushed and
// recorded. A successful hook whose output is not empty reports its last non-empty line.
func runHook(ctx context.Context, o Options, goalID, event, previousBase string) ([]HookLine, string) {
	if (event == hook.EventPublish && o.Cfg.OnPublish == "") || (event == hook.EventUpdate && o.Cfg.OnUpdate == "") {
		return nil, ""
	}
	id := o.TaskID
	var stderr bytes.Buffer
	doc, err := hook.Build(ctx, o.Store, o.Cfg, o.Paths.Root, id, event, previousBase)
	var res hook.Result
	if err == nil {
		r := hook.Runner{Store: o.Store, Cfg: o.Cfg, Root: o.Paths.Root, Stderr: &stderr}
		res, err = r.Run(ctx, event, goalID, id, doc)
	}
	var report []HookLine
	if stderr.Len() > 0 { // the runner's report of a hook that failed or timed out
		report = append(report, HookLine{Line: strings.TrimSuffix(stderr.String(), "\n"), Failed: true})
	}
	if err != nil {
		return append(report, HookLine{Line: fmt.Sprintf("hook on_%s for %s failed (%v); re-run it with `mill hook run %s`", event, id, err, id), Failed: true}), ""
	}
	if res.ExitCode != 0 || res.TimedOut {
		return report, ""
	}
	if line := lastLine(res.Tail); line != "" {
		report = append(report, HookLine{Line: fmt.Sprintf("hook on_%s for %s: %s", event, id, line)})
	}
	return report, hook.PRURL(res.Tail)
}

// lastLine is the last non-empty line of s, trimmed; "" when s has none.
func lastLine(s string) string {
	lines := strings.Split(s, "\n")
	for i := len(lines) - 1; i >= 0; i-- {
		if line := strings.TrimSpace(lines[i]); line != "" {
			return line
		}
	}
	return ""
}

// PublishTree returns the tree Publish would build now for the task in o: its own change
// applied onto the parent its stack has now, after the same dependency and path checks. It
// fetches, pushes and records nothing, so it reads the remote's base branch as last fetched.
func PublishTree(ctx context.Context, o Options) (string, error) {
	s, id := o.Store, o.TaskID
	t, err := s.GetTask(ctx, id)
	if err != nil {
		return "", err
	}
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		return "", fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", id, t.Status, err)
	}
	if br.HeadSHA == "" {
		return "", fmt.Errorf("task %s has no recorded head commit; run `mill task show %s`", id, id)
	}
	st, err := stackOf(ctx, s, o.Cfg, o.Paths.Root, t, br, o.baseTip)
	if err != nil {
		return "", err
	}
	return ownTree(ctx, o.Paths.Root, o.Cfg, id, br, st)
}

// ownTree builds the published tree of task id: its own net change (start..head) applied onto
// st's parent, never the head's whole tree, since a branch that lacks something the parent
// has would revert it. It refuses a tree that conflicts, changes other paths than the task's
// own, or differs from the gated head's tree outside the parent's own change.
func ownTree(ctx context.Context, root string, cfg config.Config, id string, br store.Branch, st stack) (string, error) {
	tree, start, err := ownChange(ctx, root, id, br, st)
	if err != nil {
		return "", err
	}
	if err := checkOwnPaths(ctx, root, id, start, br.HeadSHA, st.parentSHA, tree); err != nil {
		return "", err
	}
	if st.parentTask != "" {
		if err := checkGatedTree(ctx, root, cfg, id, br.HeadSHA, st, tree); err != nil {
			return "", err
		}
	}
	return tree, nil
}

// ownChange applies the own change of task id (start..head) onto st's parent and returns the
// resulting tree and start. It refuses a change that conflicts.
func ownChange(ctx context.Context, root, id string, br store.Branch, st stack) (tree, start string, err error) {
	start = br.StartSHA
	if start == "" {
		start = br.BaseSHA
	}
	if start == "" {
		return "", "", fmt.Errorf("task %s has no recorded starting point, so its own change cannot be told apart; rebase it with `mill task rebase %s`", id, id)
	}
	tree, conflicts, err := buildTree(ctx, root, start, br.HeadSHA, st.parentSHA)
	if err != nil {
		return "", "", fmt.Errorf("apply the own change of %s (%s..%s) onto %s: %w", id, strx.Short(start), strx.Short(br.HeadSHA), strx.Short(st.parentSHA), err)
	}
	if len(conflicts) > 0 {
		return "", "", refuse(ruleConflict, "the own change of %s (%s..%s) conflicts with %s (%s) in %s; run `mill sync` or `mill keep` so it is restacked",
			id, strx.Short(start), strx.Short(br.HeadSHA), st.onto, strx.Short(st.parentSHA), strings.Join(conflicts, ", "))
	}
	return tree, start, nil
}

// checkGatedTree refuses a tree published on an unlanded parent's review branch that differs
// from the gated head's tree in a path the parent's own unlanded change (its review head
// against the base branch) does not touch: that tree was never gated.
func checkGatedTree(ctx context.Context, root string, cfg config.Config, id, head string, st stack, tree string) error {
	diff, err := gitx.ChangedPaths(ctx, root, head, tree)
	if err != nil {
		return fmt.Errorf("compare the published tree of %s with its gated head %s: %w", id, strx.Short(head), err)
	}
	if len(diff) == 0 {
		return nil
	}
	baseRef := "refs/remotes/" + cfg.Remote + "/" + cfg.BaseBranch
	if _, err := gitx.RevParse(ctx, root, baseRef); cfg.Remote == "" || err != nil {
		baseRef = "refs/heads/" + cfg.BaseBranch
	}
	mb, err := gitx.Run(ctx, root, "merge-base", baseRef, st.parentSHA)
	if err != nil {
		return fmt.Errorf("find where %s (%s) leaves %s to check the published tree of %s: %w", st.onto, strx.Short(st.parentSHA), cfg.BaseBranch, id, err)
	}
	parentPaths, err := gitx.ChangedPaths(ctx, root, mb, st.parentSHA)
	if err != nil {
		return fmt.Errorf("list the paths the unlanded change of %s (%s..%s) touches: %w", st.parentTask, strx.Short(mb), strx.Short(st.parentSHA), err)
	}
	own := map[string]bool{}
	for _, p := range parentPaths {
		own[p] = true
	}
	var extra []string
	for _, p := range diff {
		if !own[p] {
			extra = append(extra, p)
		}
	}
	if len(extra) == 0 {
		return nil
	}
	return refuse(ruleOwnPaths, "the published tree of %s on %s would differ from its gated head %s in %s, which the unlanded change of its parent %s does not touch, so that tree was never gated; nothing was pushed. The keeper retries it once its parent has landed; to retry now %s",
		id, st.onto, strx.Short(head), strings.Join(extra, ", "), st.parentTask, retryNow(id))
}

// retryNow says how to publish a base-moved refusal again by hand: the goal's retry for a task
// of a goal, the task's own retry otherwise.
func retryNow(id string) string {
	if goalID, _ := store.SplitTaskID(id); goalID != "" {
		return fmt.Sprintf("run mill run %s --retry-blocked (or mill task retry %s)", goalID, id)
	}
	return fmt.Sprintf("run mill task retry %s", id)
}

// BaseMovedRefusal reports whether err is a refusal by the own-paths rule: the published commit
// of a task would change paths other than its own, typically because the base branch moved
// under its parent. Nothing was pushed.
func BaseMovedRefusal(err error) bool {
	var re *RefusedError
	return errors.As(err, &re) && re.Rule == ruleOwnPaths
}

// buildTree builds the published tree: the change from start to head applied onto parent.
// It returns the conflicted paths when the change does not apply. Tests replace it through
// SetTreeBuilder to prove the path check stops a wrong tree.
var buildTree = gitx.ApplyTree

// SetTreeBuilder replaces how the published tree is built and returns a function that
// restores the default. It exists for tests: they make a publish build a wrong tree and check
// that the path check refuses it.
func SetTreeBuilder(f func(ctx context.Context, dir, start, head, parent string) (tree string, conflicts []string, err error)) (restore func()) {
	prev := buildTree
	buildTree = f
	return func() { buildTree = prev }
}

// checkOwnPaths refuses a published tree whose change relative to parent touches other paths
// than the task's own net change (start..head).
func checkOwnPaths(ctx context.Context, root, id, start, head, parent, tree string) error {
	own, err := gitx.ChangedPaths(ctx, root, start, head)
	if err != nil {
		return fmt.Errorf("list the paths %s changes (%s..%s): %w", id, strx.Short(start), strx.Short(head), err)
	}
	pub, err := gitx.ChangedPaths(ctx, root, parent, tree)
	if err != nil {
		return fmt.Errorf("list the paths the published commit of %s changes: %w", id, err)
	}
	ownSet := map[string]bool{}
	for _, p := range own {
		ownSet[p] = true
	}
	pubSet := map[string]bool{}
	var extra, missing []string
	for _, p := range pub {
		pubSet[p] = true
		if !ownSet[p] {
			extra = append(extra, p)
		}
	}
	for _, p := range own {
		if !pubSet[p] {
			missing = append(missing, p)
		}
	}
	if len(extra) == 0 && len(missing) == 0 {
		return nil
	}
	var what []string
	if len(extra) > 0 {
		what = append(what, "it would also change "+strings.Join(extra, ", "))
	}
	if len(missing) > 0 {
		what = append(what, "it would not change "+strings.Join(missing, ", "))
	}
	return refuse(ruleOwnPaths, "the published commit of %s on %s must change exactly the paths of its own change (%s..%s), but %s; nothing was pushed. The keeper retries it once its parent has landed; to retry now %s",
		id, strx.Short(parent), strx.Short(start), strx.Short(head), strings.Join(what, " and "), retryNow(id))
}

// stackOf checks the dependency rule and decides the published commit's parent. A non-empty
// baseTip is the base branch commit a task whose parent landed is stacked on while its
// branch is still based on the parent's branch. A verified, approved parent with no net change
// is never published: the task goes on the review branch that parent is stacked on.
// freshBaseTip returns the base tip to build on after the remote was fetched: baseTip, or
// the fetched remote base branch when that holds baseTip and is newer. "" stays "".
func freshBaseTip(ctx context.Context, root string, cfg config.Config, baseTip string) (string, error) {
	if baseTip == "" {
		return "", nil
	}
	ref := cfg.Remote + "/" + cfg.BaseBranch
	fetched, err := gitx.RevParse(ctx, root, "refs/remotes/"+ref)
	if err != nil {
		return "", fmt.Errorf("remote %s has no branch %s after fetching it, so the base to build on is unknown: %w; push %s to %s first",
			cfg.Remote, cfg.BaseBranch, err, cfg.BaseBranch, cfg.Remote)
	}
	if fetched == baseTip {
		return baseTip, nil
	}
	newer, err := gitx.IsAncestor(ctx, root, baseTip, fetched)
	if err != nil {
		return "", fmt.Errorf("check that %s (%s) holds base tip %s: %w", ref, strx.Short(fetched), strx.Short(baseTip), err)
	}
	if newer {
		return fetched, nil
	}
	return baseTip, nil
}

func stackOf(ctx context.Context, s *store.Store, cfg config.Config, root string, t store.Task, br store.Branch, baseTip string) (stack, error) {
	deps, err := s.TaskDeps(ctx, t.ID)
	if err != nil {
		return stack{}, err
	}
	if len(deps) == 0 {
		if br.BaseSHA == "" {
			return stack{}, fmt.Errorf("task %s has no recorded base commit", t.ID)
		}
		return stack{parentSHA: br.BaseSHA, onto: cfg.BaseBranch, desc: fmt.Sprintf("on %s @%s", cfg.BaseBranch, strx.Short(br.BaseSHA))}, nil
	}
	parent := deps[0]
	if len(deps) > 1 {
		goalID, local := store.SplitTaskID(t.ID)
		pl, err := s.GoalGraph(ctx, goalID)
		if err != nil {
			return stack{}, fmt.Errorf("the task graph of goal %s could not be read, so the stack parent of %s is unknown: %w; check its tasks and dependencies with `mill goal show %s`", goalID, t.ID, err, goalID)
		}
		deepest := pl.DeepestParent(local)
		if deepest == "" {
			return stack{}, fmt.Errorf("goal %s plan has no task %s", goalID, local)
		}
		parent = store.TaskID(goalID, deepest)
		var notLanded, waitsFor []string // the same dependencies, with their status and plain
		found := false
		for _, d := range deps {
			if d == parent {
				found = true
				continue
			}
			dt, err := s.GetTask(ctx, d)
			if err != nil {
				return stack{}, err
			}
			if dt.Status != store.TaskLanded {
				notLanded = append(notLanded, fmt.Sprintf("%s is %s", d, dt.Status))
				waitsFor = append(waitsFor, d)
			}
		}
		if !found {
			return stack{}, fmt.Errorf("plan parent %s of %s is not among its stored dependencies", parent, t.ID)
		}
		if len(notLanded) > 0 {
			return stack{}, &RefusedError{Rule: ruleParent, Wait: parentWait(store.WaitForLand, waitsFor...), Msg: fmt.Sprintf(
				"fan-in task %s is stacked on %s; every other dependency must have landed first, but %s",
				t.ID, parent, strings.Join(notLanded, ", "))}
		}
	}
	pt, err := s.GetTask(ctx, parent)
	if err != nil {
		return stack{}, err
	}
	switch {
	case pt.Status == store.TaskVerified:
		st, ok, err := emptyParentStack(ctx, s, cfg, root, t, br, deps, pt)
		if err != nil {
			return stack{}, err
		}
		if ok {
			return st, nil
		}
	case store.IsPublished(pt.Status):
		if err := queuedOn(cfg, t, br, parent); err != nil {
			return stack{}, err
		}
		pb, err := s.GetBranch(ctx, parent)
		if err != nil {
			return stack{}, fmt.Errorf("parent %s is published but its branch cannot be loaded: %w", parent, err)
		}
		if pb.PublishedSHA == "" || pb.PublishedRef == "" {
			return stack{}, fmt.Errorf("parent %s is published but has no recorded published commit; publish it again with `mill review approve %s`", parent, parent)
		}
		// The child's branch holds the parent's head; if that differs from what the parent
		// published, the child's commit would carry the parent's unpublished changes.
		headTree, err := gitx.TreeOf(ctx, root, pb.HeadSHA)
		if err != nil {
			return stack{}, fmt.Errorf("parent %s: read the tree of its head %s: %w", parent, strx.Short(pb.HeadSHA), err)
		}
		pubTree, err := gitx.TreeOf(ctx, root, pb.PublishedSHA)
		if err != nil {
			return stack{}, fmt.Errorf("parent %s: read the tree of its published commit %s: %w", parent, strx.Short(pb.PublishedSHA), err)
		}
		if headTree != pubTree {
			return stack{}, &RefusedError{Rule: ruleParent, Parent: parent, Wait: parentWait(store.WaitForPublishChanges, parent), Msg: fmt.Sprintf(
				"task %s is stacked on %s, which has changes at %s that are not published (published %s); publish the parent first with `mill review approve %s`",
				t.ID, parent, strx.Short(pb.HeadSHA), strx.Short(pb.PublishedSHA), parent)}
		}
		// A branch that does not hold the parent's head is stacked on an older parent (the
		// parent was restacked or changed since): it must be restacked before it publishes.
		in, err := gitx.IsAncestor(ctx, root, pb.HeadSHA, br.HeadSHA)
		if err != nil {
			return stack{}, fmt.Errorf("check that %s holds the head of its parent %s: %w", t.ID, parent, err)
		}
		if !in {
			return stack{}, &RefusedError{Rule: ruleParent, Parent: parent, Restack: true, Wait: parentWait(store.WaitForRestack, parent), Msg: fmt.Sprintf(
				"task %s is stacked on %s, but its branch %s does not hold the parent's head %s (the parent moved since); run `mill sync` or `mill keep` so it is restacked",
				t.ID, parent, br.Name, strx.Short(pb.HeadSHA))}
		}
		if err := checkLandedDeps(ctx, s, cfg, root, t.ID, deps, parent, pb); err != nil {
			return stack{}, err
		}
		return stack{parentSHA: pb.PublishedSHA, onto: pb.PublishedRef, conflictTo: pb.Name, desc: "on " + pb.PublishedRef, parentTask: parent}, nil
	case pt.Status == store.TaskLanded:
		if br.Base != cfg.BaseBranch && baseTip != "" {
			return stack{parentSHA: baseTip, onto: cfg.BaseBranch, desc: fmt.Sprintf("on %s @%s", cfg.BaseBranch, strx.Short(baseTip))}, nil
		}
		if br.Base != cfg.BaseBranch {
			// Still based on the parent's branch, whose commits the base branch may not
			// contain (after a squash merge); sync moves it onto the base branch first.
			return stack{}, &RefusedError{Rule: ruleParent, Parent: parent, Wait: moveWait(cfg.BaseBranch), Msg: fmt.Sprintf(
				"task %s is stacked on %s, which has landed, but its branch is still based on %s; run `mill sync` to move it onto %s first",
				t.ID, parent, br.Base, cfg.BaseBranch)}
		}
		if br.BaseSHA == "" {
			return stack{}, fmt.Errorf("task %s has no recorded base commit", t.ID)
		}
		return stack{parentSHA: br.BaseSHA, onto: cfg.BaseBranch, desc: fmt.Sprintf("on %s @%s", cfg.BaseBranch, strx.Short(br.BaseSHA))}, nil
	}
	return stack{}, &RefusedError{Rule: ruleParent, Parent: parent, Wait: parentWait(store.WaitForPublish, parent), Msg: fmt.Sprintf(
		"task %s is stacked on %s, which is %s; publish it first with `mill review approve %s`", t.ID, parent, pt.Status, parent)}
}

// emptyParentStack is the stack of task t (branch br) on the verified parent pt when pt is
// approved and empty: the published review pt itself would go on, which stackOf finds through
// any empty parents of pt. ok is false when pt is not empty or is not stacked on a published
// review whose head it holds: t is then refused as on any verified parent.
func emptyParentStack(ctx context.Context, s *store.Store, cfg config.Config, root string, t store.Task, br store.Branch, deps []string, pt store.Task) (st stack, ok bool, err error) {
	if !pt.Approved {
		return stack{}, false, nil
	}
	pdeps, err := s.TaskDeps(ctx, pt.ID)
	if err != nil {
		return stack{}, false, err
	}
	if len(pdeps) == 0 {
		return stack{}, false, nil
	}
	pb, err := s.GetBranch(ctx, pt.ID)
	if err != nil {
		return stack{}, false, fmt.Errorf("parent %s is verified but its branch cannot be loaded: %w", pt.ID, err)
	}
	if pb.HeadSHA == "" || (pb.StartSHA == "" && pb.BaseSHA == "") {
		return stack{}, false, nil
	}
	empty := false
	// pt itself is never published, so whether it is empty is decided as if it were
	// published stacked; t waits for the review below it to land when it would queue.
	stacked := cfg
	stacked.PublishStacked = true
	st, err = stackOf(ctx, s, stacked, root, pt, pb, "")
	if err == nil && st.parentTask != "" {
		_, empty, err = netChange(ctx, root, cfg, pt.ID, pb, st)
	}
	var re *RefusedError
	if errors.As(err, &re) {
		return stack{}, false, nil // pt cannot be published now, so it is not known to be empty
	}
	if err != nil || !empty {
		return stack{}, false, err
	}
	if err := queuedOn(cfg, t, br, st.parentTask); err != nil {
		return stack{}, false, err
	}
	// pt holds the head of st.parentTask (stackOf), so a task that holds pt's head holds both.
	in, err := gitx.IsAncestor(ctx, root, pb.HeadSHA, br.HeadSHA)
	if err != nil {
		return stack{}, false, fmt.Errorf("check that %s holds the head of its parent %s: %w", t.ID, pt.ID, err)
	}
	if !in {
		return stack{}, false, &RefusedError{Rule: ruleParent, Parent: pt.ID, Restack: true, Wait: parentWait(store.WaitForRestack, pt.ID), Msg: fmt.Sprintf(
			"task %s is stacked on %s, but its branch %s does not hold the parent's head %s (the parent moved since); run `mill sync` or `mill keep` so it is restacked",
			t.ID, pt.ID, br.Name, strx.Short(pb.HeadSHA))}
	}
	ab, err := s.GetBranch(ctx, st.parentTask)
	if err != nil {
		return stack{}, false, fmt.Errorf("%s is published but its branch cannot be loaded: %w", st.parentTask, err)
	}
	if err := checkLandedDeps(ctx, s, cfg, root, t.ID, deps, st.parentTask, ab); err != nil {
		return stack{}, false, err
	}
	return st, true, nil
}

// queuedOn refuses task t (branch br), stacked on the published, unlanded review of parent,
// unless cfg.PublishStacked is set or t was already published stacked: t then publishes onto
// the base branch once parent has landed.
func queuedOn(cfg config.Config, t store.Task, br store.Branch, parent string) error {
	if cfg.PublishStacked || br.PublishedRef != "" || br.PublishedSHA != "" {
		return nil
	}
	return &RefusedError{Rule: ruleParent, Parent: parent, Wait: parentWait(store.WaitForLand, parent), Msg: fmt.Sprintf(
		"task %s is stacked on %s, which is published; it publishes once %s has landed", t.ID, parent, parent)}
}

// checkLandedDeps refuses task id, stacked on the published parent pb, when the review commit
// of its parent does not contain the landed commit of one of its landed dependencies: the
// task's own change does not carry what that dependency brought (its branch already held
// it), so the published commit would lack it. The parent must be restacked onto the base
// branch first.
func checkLandedDeps(ctx context.Context, s *store.Store, cfg config.Config, root, id string, deps []string, parent string, pb store.Branch) error {
	var missing []string
	for _, d := range deps {
		if d == parent {
			continue
		}
		dt, err := s.GetTask(ctx, d)
		if err != nil {
			return err
		}
		if dt.Status != store.TaskLanded {
			continue
		}
		commit, err := s.LandedCommit(ctx, d)
		if err != nil {
			return err
		}
		if commit == "" {
			// No landing commit is recorded (a status set by hand or an old event): the
			// gated-tree check (checkGatedTree) still refuses a published tree lacking it.
			continue
		}
		in, err := gitx.IsAncestor(ctx, root, commit, pb.PublishedSHA)
		if err != nil {
			return fmt.Errorf("check that %s (%s) holds %s, which landed in %s: %w", pb.PublishedRef, strx.Short(pb.PublishedSHA), d, strx.Short(commit), err)
		}
		if !in {
			missing = append(missing, fmt.Sprintf("%s (landed in %s)", d, strx.Short(commit)))
		}
	}
	if len(missing) == 0 {
		return nil
	}
	w := parentWait(store.WaitForRestack, parent)
	w.Ref = parent
	return &RefusedError{Rule: ruleParent, Parent: parent, RestackParent: true, Wait: w, Msg: fmt.Sprintf(
		"task %s depends on %s, but its parent %s is published on %s at %s, which does not contain it, so the published commit would lack it; the parent %s must be restacked onto %s first (`mill sync` or `mill keep` restack it), then %s publishes",
		id, strings.Join(missing, ", "), parent, pb.PublishedRef, strx.Short(pb.PublishedSHA), parent, cfg.BaseBranch, id)}
}

// GateAtHead re-runs the task's gate (check_cmd and its checks) at the branch head in its
// worktree and records a task-gate event. phase names the log directory (runs/<id>/<phase>) and
// is recorded in the event. It does not change the branch row: the caller records gate_sha.
//
// When a gate with the same commands already passed on the worktree's HEAD tree, it is
// reused: no command runs, the task-gate event is marked reused and "gate reused (tree <sha>)"
// is printed. A pass is recorded for reuse; a failure never is.
//
// Under a run whose executor runs gate commands (pipeline.WithGateEnd) the gate is a queued
// gate command, or the one of the same key already queued or running, whose result it waits
// for (queuedGate). Otherwise it runs at once: it takes a gate slot (max_parallel_gates) first
// and frees it on every path.
//
// A gate that passes only because its failures passed on a re-run is a *FlakyGateError, for
// which the caller holds the task. In phase PhaseRebase it passes.
//
// The gate of a task that is being moved (its claim has a move phase) advances that phase as
// it waits and runs; a gate never starts a move phase.
func GateAtHead(ctx context.Context, o Options, t store.Task, br store.Branch, phase string) (gate.Result, error) {
	tree, err := headTree(ctx, br, t)
	if err != nil {
		return gate.Result{}, err
	}
	if g, ok, err := reuseGate(ctx, o, t, br, phase, tree); err != nil || ok {
		return g, err
	}
	if err := gateActivity(o, "waiting for gate"); err != nil {
		return gate.Result{}, err
	}
	if runsQueuedGates(ctx) {
		return queuedGate(ctx, o, t, br, phase, tree)
	}
	max := o.MaxParallelGates
	if max < 1 {
		max = o.Cfg.MaxParallelGates
	}
	if max < 1 {
		max = 1
	}
	poll := o.GateSlotPoll
	if poll <= 0 {
		poll = DefaultGateSlotPoll
	}
	h := o.Host
	if h == nil {
		h = host.NewExec()
	}
	// While every slot is held the task is in phase PhaseGateWait; it gets its phase back
	// once a slot is taken or the wait ends.
	var (
		cur      store.Task
		waited   bool
		waitErr  error
		acquired bool
	)
	phaseBack := func() error {
		if !waited {
			return nil
		}
		waited = false
		if err := o.Store.SetTaskStatus(context.WithoutCancel(ctx), t.ID, cur.Status, cur.Phase, cur.Reason); err != nil {
			return fmt.Errorf("give %s its phase back after waiting for a gate slot: %w", t.ID, err)
		}
		return nil
	}
	logDir := filepath.Join(o.Paths.Runs, t.ID, phase)
	// advance changes the move phase of a task being moved; it records nothing for another.
	advance := func(step, dir string) error {
		if err := o.Store.AdvanceMovePhase(ctx, t.ID, step, dir); err != nil {
			return fmt.Errorf("%s: record move phase %q on its claim: %w", t.ID, step, err)
		}
		return nil
	}
	probe := o.LoadProbe
	if probe == nil {
		probe = LoadWaitSystem()
	}
	loadPoll := o.LoadPoll
	if loadPoll <= 0 {
		loadPoll = DefaultLoadPoll
	}
	liveFn := o.Config
	if liveFn == nil {
		liveFn = ConfigFrom(ctx)
	}
	loadCfg := func() config.Config {
		if liveFn != nil {
			return liveFn()
		}
		return o.Cfg
	}
	var triage *gate.Triage
	var fix flakyfix.Proposal // how a flaky gate is fixed
	if o.Cfg.GateRerun {
		triage = &gate.Triage{
			Rerun:  true,
			Narrow: o.Cfg.Rerun,
			OnFlaky: func(flaky []string, flakyTests map[string][]string, runs []gate.FlakyRun) (err error) {
				fix, err = recordFlaky(ctx, o, t, br, phase, flaky, flakyTests, runs)
				return err
			},
		}
	}
	in, err := gateInput(ctx, o, t, br, phase, logDir)
	if err != nil {
		return gate.Result{}, err
	}
	d := gatecmd.Deps{Store: o.Store, Config: loadCfg, Paths: o.Paths, Host: h, Log: o.Out, LoadProbe: probe, LoadPoll: loadPoll}
	out, err := gatecmd.RunSpec(ctx, d, in, gatecmd.Hooks{
		Prefix: t.ID,
		Triage: triage,
		OnLoadWait: func(float64) {
			if err := gateActivity(o, store.PhaseLoadWait); err != nil && waitErr == nil {
				waitErr = err
			}
			if err := advance(store.MovePhaseGating, logDir); err != nil && waitErr == nil {
				waitErr = err
			}
		},
		OnReuse: gateReuse(o, t, br, phase, tree),
		Slot: &gate.Slot{
			Store: o.Store, Holder: store.GateHolder{TaskID: t.ID, PID: os.Getpid(), Priority: store.KeeperGatePriority}, Max: max, Poll: poll,
			OnWait: func() {
				if cur, waitErr = o.Store.GetTask(ctx, t.ID); waitErr != nil {
					return
				}
				if waitErr = o.Store.SetTaskStatus(ctx, t.ID, cur.Status, store.PhaseGateWait, cur.Reason); waitErr != nil {
					return
				}
				waited = true
				waitErr = advance(store.MovePhaseWaitingForSlot, "")
				if o.Out != nil {
					fmt.Fprintf(o.Out, "%s: waiting for a free gate slot (max_parallel_gates = %d)\n", t.ID, max)
				}
			},
		},
		OnAcquired: func() error {
			acquired = true
			if err := errors.Join(waitErr, phaseBack()); err != nil {
				return err
			}
			if err := advance(store.MovePhaseGating, logDir); err != nil {
				return err
			}
			return gateActivity(o, "gate")
		},
		// The processes are already killed, so they are recorded even when the gate was
		// interrupted.
		Leftovers: leftovers{o: o, id: t.ID, phase: phase},
		Record: func(ctx context.Context, g gate.Result) error {
			if ctx.Err() != nil {
				return fmt.Errorf("gate re-run interrupted: %w", ctx.Err())
			}
			return recordGate(ctx, o, t, br, g, phase, map[string]any{"tree": tree})
		},
	})
	if !acquired && err != nil {
		// The wait ended without a slot (interrupted, or a failed acquire): give the phase
		// back here.
		err = errors.Join(err, waitErr, phaseBack())
	}
	if err == nil && out.Triage != nil {
		// A pass on the re-run was never recorded for reuse.
		if tr := out.Triage; tr.Gate.Passed && len(tr.Flaky) > 0 && phase != PhaseRebase {
			return gate.Result{}, flakyGate(ctx, o, t, br, phase, tr.Flaky, tr.FlakyTests, tr.FlakyRuns, fix)
		}
		return heldForFixGoal(ctx, o, t, br, phase, out.Triage.Gate)
	}
	if err != nil {
		return out.Result, err
	}
	return heldForFixGoal(ctx, o, t, br, phase, out.Result)
}

// recordFlaky records the gate-flaky event of the flaky commands of a gate of phase, prints it
// and returns what fixes their flaky tests (proposeFix).
func recordFlaky(ctx context.Context, o Options, t store.Task, br store.Branch, phase string, flaky []string, tests map[string][]string, runs []gate.FlakyRun) (flakyfix.Proposal, error) {
	data := map[string]any{"phase": phase, "commands": flaky}
	if len(runs) > 0 {
		data["runs"] = gate.FlakyEventRuns(runs)
	}
	if len(tests) > 0 {
		data["tests"] = tests
	}
	seq, err := o.Store.AppendEvent(context.WithoutCancel(ctx), "gate-flaky", "", t.ID, data)
	if err != nil {
		return flakyfix.Proposal{}, err
	}
	if o.Out != nil {
		fmt.Fprintf(o.Out, "%s %s gate flaky (passed on a re-run): %s\n", t.ID, phase, strings.Join(flaky, "; "))
	}
	return proposeFix(ctx, o, t, br, phase, seq, runs), nil
}

// flakyGate is the *FlakyGateError of a gate of phase whose flaky commands passed on a re-run,
// with fix what fixes them; another error when it cannot be made.
func flakyGate(ctx context.Context, o Options, t store.Task, br store.Branch, phase string, flaky []string, tests map[string][]string, runs []gate.FlakyRun, fix flakyfix.Proposal) error {
	if ctx.Err() != nil {
		return fmt.Errorf("gate re-run interrupted: %w", ctx.Err())
	}
	fe := &FlakyGateError{TaskID: t.ID, Phase: phase, Head: br.HeadSHA, Commands: flaky,
		Tests: tests, Goals: fix.Goals, Reason: fix.BlockReason(runs)}
	if fix.AllLanded() {
		fe.Landed = fix.Landed
		next := "retry this task"
		moves, err := nextPassMoves(ctx, o, t, fix.Landed)
		if err != nil {
			return fmt.Errorf("find whether the next sync moves %s onto the fix of its flaky test: %w", t.ID, err)
		}
		if moves {
			next = "the next sync moves this task onto it"
		}
		fe.Reason = fix.LandedReason(runs, o.Cfg.BaseBranch, next)
	}
	return fe
}

// heldForFixGoal returns g, a gate result of phase, unchanged unless it is a failed sync or
// keeper gate whose failures an open flaky-fix goal covers: then it returns a
// *FlakyGateError naming that goal, so that the caller holds the task and mill retries it
// when the goal lands. A failure the matcher cannot read is an error, never a pass.
func heldForFixGoal(ctx context.Context, o Options, t store.Task, br store.Branch, phase string, g gate.Result) (gate.Result, error) {
	if g.Passed || (phase != "sync" && phase != "keeper") {
		return g, nil
	}
	goal, ok, err := flakyfix.OpenGoalFor(ctx, o.Store, flakyfix.GateFailures(g))
	if err != nil {
		return gate.Result{}, fmt.Errorf("find whether an open fix goal covers the failures of the %s gate of %s: %w; the gate failed: %s", phase, t.ID, err, strings.ReplaceAll(failedCmds(g), "\n", "; "))
	}
	if !ok {
		return g, nil
	}
	var cmds []string
	tests := map[string][]string{}
	for _, c := range g.Commands {
		if c.Skipped || (c.Exit == 0 && c.Error == "") {
			continue
		}
		cmds = append(cmds, c.Cmd)
		f := flakyfix.GateFailures(gate.Result{Commands: []gate.CmdResult{c}})
		for _, ft := range f.Tests {
			if !slices.Contains(tests[c.Cmd], ft.Name) {
				tests[c.Cmd] = append(tests[c.Cmd], ft.Name)
			}
		}
	}
	var fixes []string
	for _, n := range goal.FlakyNames {
		fixes = append(fixes, n.Name)
	}
	what := "its flaky failures"
	if len(fixes) > 0 {
		what = strings.Join(fixes, ", ")
	}
	return gate.Result{}, &FlakyGateError{TaskID: t.ID, Phase: phase, Head: br.HeadSHA, Commands: cmds, Tests: tests,
		Goals: []string{goal.ID},
		Reason: fmt.Sprintf("the %s gate failed on what open goal %s fixes (%s); mill retries this task when %s lands",
			phase, goal.ID, what, goal.ID)}
}

// proposeFix proposes a draft goal that fixes the flaky tests of runs, recorded in the
// gate-flaky event seq, and prints the goal when it is new. It returns what fixes them, which
// may have landed without br holding it. An interrupted gate proposes nothing. An error is
// printed and nothing is returned.
func proposeFix(ctx context.Context, o Options, t store.Task, br store.Branch, phase string, seq int64, runs []gate.FlakyRun) flakyfix.Proposal {
	if ctx.Err() != nil {
		return flakyfix.Proposal{}
	}
	p, err := flakyfix.Propose(context.WithoutCancel(ctx), o.Store, o.Cfg, flakyfix.Seen{
		TaskID: t.ID, Where: "the " + phase + " gate", EventSeq: seq, Runs: runs, Dir: o.Paths.Root, Head: br.HeadSHA,
	})
	if err != nil {
		w := o.Out
		if w == nil {
			w = os.Stderr
		}
		fmt.Fprintf(w, "%s %s gate: no goal was created to fix the flaky test: %v; plan the fix by hand with `mill plan`\n", t.ID, phase, err)
		return flakyfix.Proposal{}
	}
	if p.New != "" && o.Out != nil {
		fmt.Fprintf(o.Out, "%s %s gate: created goal %s (draft): %s; approve it with `mill plan approve %s`\n", t.ID, phase, p.New, p.Title, p.New)
	}
	return p
}

// FailedCommands lists the failing commands of a gate result, one per line.
func FailedCommands(g gate.Result) string { return failedCmds(g) }

// ReusedGateAtHead reuses a gate that already passed with the task's commands on the tree of
// the worktree's HEAD, as GateAtHead does, without running any command: ok is false when there
// is none to reuse. A reuse records a task-gate event marked reused.
func ReusedGateAtHead(ctx context.Context, o Options, t store.Task, br store.Branch, phase string) (g gate.Result, ok bool, err error) {
	tree, err := headTree(ctx, br, t)
	if err != nil {
		return gate.Result{}, false, err
	}
	return reuseGate(ctx, o, t, br, phase, tree)
}

func fp(o Options, t store.Task) string {
	return store.GateFingerprint(o.Cfg.CheckCmd, t.Checks, o.Cfg.GateEnv, o.Cfg.TestReports)
}

// headTree checks the worktree of br can be gated and returns its HEAD tree.
func headTree(ctx context.Context, br store.Branch, t store.Task) (string, error) {
	if br.Worktree == "" {
		return "", fmt.Errorf("task %s has no worktree to re-run the gate in", t.ID)
	}
	if !gitx.IsWorktreeOn(ctx, br.Worktree, br.Name) {
		return "", fmt.Errorf("%s is not a worktree on %s, so the gate cannot be re-run at the head", br.Worktree, br.Name)
	}
	if dirty, err := gitx.HasChanges(ctx, br.Worktree); err != nil {
		return "", err
	} else if dirty {
		return "", fmt.Errorf("worktree %s has uncommitted changes; commit or discard them before publishing", br.Worktree)
	}
	return gitx.HeadTree(ctx, br.Worktree)
}

// reuseGate reuses a gate with the same commands that already passed on tree; ok is false
// when there is none. A reuse runs no command, so it takes no gate slot and tells
// GateActivity nothing.
func reuseGate(ctx context.Context, o Options, t store.Task, br store.Branch, phase, tree string) (gate.Result, bool, error) {
	in, err := gateInput(ctx, o, t, br, phase, "")
	if err != nil {
		return gate.Result{}, false, err
	}
	out, ok, err := gatecmd.ReusedSpec(ctx, gatecmd.Deps{Store: o.Store, Paths: o.Paths}, in, gatecmd.Hooks{OnReuse: gateReuse(o, t, br, phase, tree)})
	if err != nil || !ok {
		return gate.Result{}, false, err
	}
	return out.Result, true, nil
}

// gateInput is the gate of the head of br: the check commands of t at the worktree's HEAD.
func gateInput(ctx context.Context, o Options, t store.Task, br store.Branch, phase, logDir string) (gatecmd.Input, error) {
	commit, err := gitx.RevParse(ctx, br.Worktree, "HEAD")
	if err != nil {
		return gatecmd.Input{}, fmt.Errorf("read the head of %s in %s: %w", t.ID, br.Worktree, err)
	}
	return gatecmd.Input{
		Commit: commit, TaskID: t.ID, Dir: br.Worktree,
		Cmds:        strx.NonEmpty(append([]string{o.Cfg.CheckCmd}, t.Checks...)),
		Fingerprint: fp(o, t), Label: t.ID + " " + phase + " gate", LogDir: logDir,
	}, nil
}

// gateReuse is the reuse step of a gate at the head of br: a hit records the task-gate event
// marked reused and prints "gate reused (tree <sha>)".
func gateReuse(o Options, t store.Task, br store.Branch, phase, tree string) func(context.Context, gate.Result, string) error {
	return func(ctx context.Context, g gate.Result, reusedFrom string) error {
		if err := recordGate(ctx, o, t, br, g, phase, map[string]any{"reused": true, "tree": tree, "reused_from": reusedFrom}); err != nil {
			return err
		}
		if o.Out != nil {
			fmt.Fprintf(o.Out, "%s: gate reused (tree %s)\n", t.ID, tree)
		}
		return nil
	}
}

// gateActivity tells o.GateActivity, if set, that the gate is at step.
func gateActivity(o Options, step string) error {
	if o.GateActivity == nil {
		return nil
	}
	return o.GateActivity(step)
}

// recordGate appends the task-gate event of a gate at the branch head, with extra fields.
func recordGate(ctx context.Context, o Options, t store.Task, br store.Branch, g gate.Result, phase string, extra map[string]any) error {
	n, err := o.Store.MaxAttemptN(ctx, t.ID)
	if err != nil {
		return err
	}
	data := map[string]any{"attempt": n, "head": br.HeadSHA, "result": g, phase: true}
	for k, v := range extra {
		data[k] = v
	}
	_, err = o.Store.AppendEvent(ctx, "task-gate", "", t.ID, data)
	return err
}

// leftovers logs and records the processes the gate's commands left running, which the gate
// killed. A failure to record is a warning and leaves the gate's outcome alone.
type leftovers struct {
	o         Options
	id, phase string
}

func (l leftovers) RecordLeftovers(ctx context.Context, _ string, g gate.Result) error {
	logf := func(format string, a ...any) {
		if l.o.Out != nil {
			fmt.Fprintf(l.o.Out, "%s %s: "+format+"\n", append([]any{l.id, l.phase}, a...)...)
		}
	}
	for _, c := range g.Commands {
		if len(c.Leftover) == 0 {
			continue
		}
		logf("killed %d leftover process(es) started by the gate: %s", len(c.Leftover), strings.Join(c.Leftover, ", "))
		data := map[string]any{"role": "gate", "phase": l.phase, "cmd": c.Cmd, "commands": c.Leftover}
		if _, err := l.o.Store.AppendEvent(ctx, "leftover_killed", "", l.id, data); err != nil {
			logf("warning: could not record the killed leftover processes: %v", err)
		}
	}
	return nil
}

func failedCmds(g gate.Result) string {
	if len(g.Commands) == 0 {
		return "  " + g.Reason
	}
	var b strings.Builder
	for _, c := range g.Commands {
		if c.Passed() {
			continue
		}
		what := fmt.Sprintf("exit %d", c.Exit)
		if c.Error != "" {
			what = c.Error
		}
		fmt.Fprintf(&b, "  %s (%s; log %s)\n", c.Cmd, what, c.LogPath)
	}
	return strings.TrimRight(b.String(), "\n")
}

// message is the published commit's message (RV6): commit_message rendered on the task, then
// the Mill-* trailers. root is the repository root whose id is written as Mill-Repo; the id is
// created when the repository has none yet.
func message(ctx context.Context, s *store.Store, cfg config.Config, root string, t store.Task, br store.Branch, st stack) (string, error) {
	d, err := hook.MessageData(ctx, s, cfg, t, br, st.desc)
	if err != nil {
		return "", err
	}
	text, err := config.RenderCommitMessage(cfg, d)
	if err != nil {
		return "", fmt.Errorf("render the commit message of %s: %w; fix it in .mill/config.toml", t.ID, err)
	}
	var b strings.Builder
	b.WriteString(strings.TrimRightFunc(text, unicode.IsSpace))
	fmt.Fprintf(&b, "\n\nMill-Task: %s\n", t.ID)
	if t.GoalID != "" {
		fmt.Fprintf(&b, "Mill-Goal: %s\n", t.GoalID)
	}
	repoID, err := s.RepoID(ctx, root)
	if err != nil {
		return "", err
	}
	fmt.Fprintf(&b, "Mill-Repo: %s\n", repoID)
	fmt.Fprintf(&b, "Mill-Base: %s\n", st.parentSHA)
	return b.String(), nil
}

type configKey struct{}

// WithConfig returns ctx carrying cfg, the current config of a long-running process: a gate
// started under the returned context whose Options.Config is nil reads its load wait settings
// from cfg on each poll. A nil cfg returns ctx unchanged.
func WithConfig(ctx context.Context, cfg func() config.Config) context.Context {
	if cfg == nil {
		return ctx
	}
	return context.WithValue(ctx, configKey{}, cfg)
}

// ConfigFrom returns the config func ctx carries (WithConfig), or nil.
func ConfigFrom(ctx context.Context) func() config.Config {
	cfg, _ := ctx.Value(configKey{}).(func() config.Config)
	return cfg
}
