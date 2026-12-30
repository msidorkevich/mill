// Package hook builds what mill hands to the operator's hook scripts (HK1, HK2). The core
// never knows which forge a hook talks to: the document carries only git and mill facts.
package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/skiptest"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// Schema is the version of the document a hook receives on stdin.
const Schema = "mill/hook@1"

// The events a hook runs for.
const (
	EventPublish = "publish" // after a task's first publish
	EventUpdate  = "update"  // after a later push of a published task, or a change of its base
	EventStatus  = "status"  // to read the review status of a published task
	EventReady   = "ready"   // to mark the task's PR ready for review
	// EventStale sets the mill/merge-order status of the PR's current head to failure: its
	// parent landed and it waits to be re-published.
	EventStale = "stale"
	// EventRerun asks the status hook to re-run the failed CI of the task's published head.
	EventRerun = "rerun"
	// EventBaseStatus reads the CI status of the base branch's head; it belongs to no task.
	EventBaseStatus = "base-status"
)

// The on_event events: a task reached a status, or an item needs the operator.
const (
	EventBlocked  = "blocked"   // a task was blocked
	EventFailed   = "failed"    // a task failed
	EventVerified = "verified"  // a task was verified
	EventLanded   = "landed"    // a task's PR merged
	EventNeedsYou = "needs_you" // an item of `mill needs` appeared
	EventRunDied  = "run_died"  // a `mill run` stopped without finishing
)

// IsOnEvent reports whether event runs the on_event hook.
func IsOnEvent(event string) bool {
	switch event {
	case EventBlocked, EventFailed, EventVerified, EventLanded, EventNeedsYou, EventRunDied:
		return true
	}
	return false
}

// Document is the JSON a hook reads on stdin.
type Document struct {
	Schema string `json:"schema"`
	Event  string `json:"event"`
	GoalID string `json:"goal_id"`
	// MergeFirst lists the task's published or landed dependencies, in plan order: their
	// PRs merge before this one. Never null. It precedes task_id so the task's own task_id
	// stays the last one in the JSON, which hooks that grab the last match rely on.
	MergeFirst  []MergeFirst `json:"merge_first"`
	TaskID      string       `json:"task_id"`
	Title       string       `json:"title"`
	Description string       `json:"description"` // the rendered pr_description, without Mill-* trailers
	// ReviewBranch is the branch the task is published to; BaseBranch is the branch its PR
	// targets: the parent's review branch for a stacked task, otherwise the base branch.
	ReviewBranch string `json:"review_branch"`
	BaseBranch   string `json:"base_branch"`
	// RepoBaseBranch is the configured base branch, set only when BaseBranch is another one.
	RepoBaseBranch string `json:"repo_base_branch,omitempty"`
	// PreviousBase is the base branch before an update changed it; empty when it did not.
	PreviousBase string `json:"previous_base,omitempty"`
	HeadSHA      string `json:"head_sha"` // the published commit
	Remote       string `json:"remote"`
	RemoteURL    string `json:"remote_url"`
	// ParentTaskID and ParentReviewBranch are set for a stacked task: its parent is
	// published and has not landed.
	ParentTaskID       string `json:"parent_task_id,omitempty"`
	ParentReviewBranch string `json:"parent_review_branch,omitempty"`
	// StackPosition is 1 for the bottom of a stack, 2 for the task stacked on it, and so on.
	StackPosition int             `json:"stack_position"`
	Verifier      Verifier        `json:"verifier"`
	Gate          Gate            `json:"gate"`
	CostUSD       float64         `json:"cost_usd"`
	SkippedTests  []skiptest.Skip `json:"skipped_tests"` // the test skips the task added
	// CIProbe is set on a status event for a CI probe branch: task_id is empty,
	// review_branch names the probe branch, head_sha is its head, and the hook must not
	// look up a PR.
	CIProbe bool `json:"ci_probe"`
	// Status and Reason are the task's status and its reason, set on an on_event document
	// for a task.
	Status string `json:"status,omitempty"`
	Reason string `json:"reason,omitempty"`
	// Item is what needs the operator, set on a needs_you document.
	Item *Item `json:"item,omitempty"`
}

// Item is one thing that needs the operator, as `mill needs` lists it.
type Item struct {
	Kind    string `json:"kind"`
	Text    string `json:"text"`
	Command string `json:"command"` // the command that resolves it
	Key     string `json:"key"`     // identifies the item across runs
	PRURL   string `json:"pr_url,omitempty"`
}

// MergeFirst is a dependency whose PR merges before the task's.
type MergeFirst struct {
	TaskID       string `json:"task_id"`
	ReviewBranch string `json:"review_branch"`
	PRURL        string `json:"pr_url"`    // "" when no publish or update hook printed one
	PRNumber     int    `json:"pr_number"` // 0 when the URL has none
	Landed       bool   `json:"landed"`
}

// Verifier is the task's latest verdict.
type Verifier struct {
	Verdict string `json:"verdict"`
	Summary string `json:"summary"`
}

// Gate is the task's latest gate result and the commit it ran at.
type Gate struct {
	Passed bool   `json:"passed"`
	SHA    string `json:"sha"`
}

// Build assembles the document for a published task. root is the repository, event one of
// EventPublish, EventUpdate, EventStatus, EventReady, EventStale and EventRerun, previousBase the base branch before an update
// ("" when it did not change).
func Build(ctx context.Context, s *store.Store, cfg config.Config, root string, taskID, event, previousBase string) (Document, error) {
	switch event {
	case EventPublish, EventUpdate, EventStatus, EventReady, EventStale, EventRerun:
	default:
		return Document{}, fmt.Errorf("build the hook document of %s: unknown hook event %q: use %s, %s, %s, %s, %s or %s",
			taskID, event, EventPublish, EventUpdate, EventStatus, EventReady, EventStale, EventRerun)
	}
	t, err := s.GetTask(ctx, taskID)
	if err != nil {
		return Document{}, fmt.Errorf("build the hook document of %s: %w", taskID, err)
	}
	// A task blocked until CI is green keeps its published head, which Poll still queries.
	waitsForCI := t.Status == store.TaskBlocked && t.BlockClear != nil && t.BlockClear.Kind == store.ClearCIGreen
	if !store.IsPublished(t.Status) && !waitsForCI {
		return Document{}, fmt.Errorf("task %s is %s, not published, so there is nothing for a hook to describe; publish it first with `mill review approve %s`",
			taskID, t.Status, taskID)
	}
	br, err := s.GetBranch(ctx, taskID)
	if err != nil {
		return Document{}, fmt.Errorf("task %s is published but its branch cannot be loaded: %w", taskID, err)
	}
	if br.PublishedRef == "" || br.PublishedSHA == "" {
		return Document{}, fmt.Errorf("task %s is published but has no recorded published commit; publish it again with `mill review approve %s`", taskID, taskID)
	}
	d := Document{
		Schema: Schema, Event: event, GoalID: t.GoalID, TaskID: t.ID, Title: t.Title,
		ReviewBranch: br.PublishedRef, HeadSHA: br.PublishedSHA, PreviousBase: previousBase,
		Remote: cfg.Remote, BaseBranch: cfg.BaseBranch, StackPosition: 1,
		SkippedTests: []skiptest.Skip{}, MergeFirst: []MergeFirst{},
	}

	parents, err := gitx.Run(ctx, root, "log", "-1", "--format=%P", br.PublishedSHA)
	if err != nil {
		return Document{}, fmt.Errorf("read the published commit %s of %s; fetch %s and try again: %w", br.PublishedSHA, taskID, cfg.Remote, err)
	}
	parentSHA, _, _ := strings.Cut(parents, " ")
	onto := br.PublishedOnto
	if onto == "" {
		onto = cfg.BaseBranch
	}
	stacked := "on " + onto
	if !strings.HasPrefix(onto, gitx.ReviewPrefix) {
		stacked = fmt.Sprintf("on %s @%s", onto, strx.Short(parentSHA))
	}
	md, err := MessageData(ctx, s, cfg, t, br, stacked)
	if err != nil {
		return Document{}, fmt.Errorf("build the description of %s: %w", taskID, err)
	}
	desc, err := config.RenderPRDescription(cfg, md)
	if err != nil {
		return Document{}, fmt.Errorf("build the description of %s: %w; fix it in .mill/config.toml", taskID, err)
	}
	d.Description = strings.TrimRightFunc(desc, unicode.IsSpace)
	d.RemoteURL, err = gitx.RemoteURL(ctx, root, cfg.Remote)
	if err != nil {
		return Document{}, fmt.Errorf("remote %q is not configured in git; add it with `git remote add %s <url>` or set `remote` in the config: %w",
			cfg.Remote, cfg.Remote, err)
	}

	// The stack: the direct parent sets the base, every published ancestor below adds one.
	seen := map[string]bool{taskID: true}
	for cur, first := taskID, true; ; first = false {
		p, err := directParent(ctx, s, cur)
		if err != nil {
			return Document{}, err
		}
		if p == "" || seen[p] {
			break
		}
		if p, err = reviewParent(ctx, s, cur, p); err != nil {
			return Document{}, err
		}
		seen[p] = true
		pt, err := s.GetTask(ctx, p)
		if err != nil {
			return Document{}, fmt.Errorf("load %s, an ancestor of %s: %w", p, taskID, err)
		}
		if !store.IsPublished(pt.Status) {
			break
		}
		if first {
			pb, err := s.GetBranch(ctx, p)
			if err != nil {
				return Document{}, fmt.Errorf("parent %s of %s is published but its branch cannot be loaded: %w", p, taskID, err)
			}
			ref := pb.PublishedRef
			if ref == "" {
				ref = gitx.ReviewPrefix + p
			}
			d.ParentTaskID, d.ParentReviewBranch, d.BaseBranch = p, ref, ref
		}
		d.StackPosition++
		cur = p
	}

	if d.BaseBranch != cfg.BaseBranch {
		d.RepoBaseBranch = cfg.BaseBranch
	}

	if d.MergeFirst, err = mergeFirst(ctx, s, taskID); err != nil {
		return Document{}, err
	}

	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return Document{}, fmt.Errorf("read the events of %s: %w", taskID, err)
	}
	verdict, err := latest(evs, &d, br)
	if err != nil {
		return Document{}, fmt.Errorf("task %s: %w", taskID, err)
	}
	if !verdict {
		return Document{}, fmt.Errorf("task %s: no recorded verdict; a published task always has one, so check the mill database", taskID)
	}
	usage, err := s.TaskUsage(ctx, taskID)
	if err != nil {
		return Document{}, fmt.Errorf("read the cost of %s: %w", taskID, err)
	}
	d.CostUSD = usage.CostUSD
	return d, nil
}

// MessageData is what the commit_message and pr_description templates of task t are rendered
// on. br is its branch: the gate passed when br.GateSHA is br.HeadSHA, otherwise it was
// deferred to CI. stacked says what the published commit goes on ("on review/<parent>" or
// "on <base> @<short sha>").
func MessageData(ctx context.Context, s *store.Store, cfg config.Config, t store.Task, br store.Branch, stacked string) (config.MessageData, error) {
	d := config.MessageData{
		Title: strx.OneLine(t.Title), TaskID: t.ID, GoalID: t.GoalID, Stacked: stacked,
		GatePassed: br.GateSHA == br.HeadSHA, GateSHA: strx.Short(br.HeadSHA),
	}
	if t.GoalID != "" {
		g, err := s.GetGoal(ctx, t.GoalID)
		if err != nil {
			return config.MessageData{}, err
		}
		d.GoalTitle = strx.OneLine(g.Title)
	}
	for _, a := range t.Acceptance {
		d.Acceptance = append(d.Acceptance, strx.OneLine(a))
	}
	for _, c := range append([]string{cfg.CheckCmd}, t.Checks...) {
		if strings.TrimSpace(c) != "" {
			d.GateCommands = append(d.GateCommands, strx.OneLine(c))
		}
	}
	verdict, summary, err := verifierSummary(ctx, s, t.ID)
	if err != nil {
		return config.MessageData{}, err
	}
	d.Verdict = verdict
	d.Summary, d.SummaryCut = trimSummary(summary)
	usage, err := s.TaskUsage(ctx, t.ID)
	if err != nil {
		return config.MessageData{}, err
	}
	d.CostUSD = usage.CostUSD
	if d.Attempts, err = s.MaxAttemptN(ctx, t.ID); err != nil {
		return config.MessageData{}, err
	}
	return d, nil
}

// verifierSummary is the verdict and summary of the task's last verdict.
func verifierSummary(ctx context.Context, s *store.Store, id string) (string, string, error) {
	evs, err := s.TaskEvents(ctx, id)
	if err != nil {
		return "", "", err
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != "task-verdict" {
			continue
		}
		var d struct {
			Verdict prompt.VerifierOutput `json:"verdict"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", "", fmt.Errorf("corrupt task-verdict event %d: %w", evs[i].Seq, err)
		}
		return string(d.Verdict.Verdict), strx.OneLine(d.Verdict.Summary), nil
	}
	return "", "", errors.New("task " + id + " has no recorded verdict")
}

// summaryLimit is how many characters of the verifier summary the description keeps.
const summaryLimit = 600

// trimSummary keeps the first summaryLimit characters of s, cut at a word
// boundary and ended with "…"; cut reports whether anything was dropped.
func trimSummary(s string) (string, bool) {
	r := []rune(s)
	if len(r) <= summaryLimit {
		return s, false
	}
	head := r[:summaryLimit]
	if !unicode.IsSpace(r[summaryLimit]) {
		if i := lastSpace(head); i > 0 {
			head = head[:i]
		}
	}
	return strings.TrimRightFunc(string(head), unicode.IsSpace) + "…", true
}

func lastSpace(r []rune) int {
	for i := len(r) - 1; i >= 0; i-- {
		if unicode.IsSpace(r[i]) {
			return i
		}
	}
	return -1
}

// EventDocument assembles the on_event document. For a task (taskID set) it works in any
// status, published or not: it carries the task's status and reason and whatever the task
// has so far (branch, verdict, gate, cost); review_branch is set once it is published. For
// a goal-level needs_you item taskID is empty and the document carries only the goal and the
// item. item is required for EventNeedsYou and must be nil otherwise. remote_url and
// description are always empty: the hook needs no git to report an event.
func EventDocument(ctx context.Context, s *store.Store, cfg config.Config, event, goalID, taskID string, item *Item) (Document, error) {
	subject := taskID
	if subject == "" {
		subject = "goal " + goalID
	}
	switch {
	case !IsOnEvent(event):
		return Document{}, fmt.Errorf("build the on_event document of %s: unknown event %q: use %s, %s, %s, %s, %s or %s",
			subject, event, EventBlocked, EventFailed, EventVerified, EventLanded, EventNeedsYou, EventRunDied)
	case event == EventNeedsYou && item == nil:
		return Document{}, fmt.Errorf("build the %s document of %s: no item given", event, subject)
	case event != EventNeedsYou && item != nil:
		return Document{}, fmt.Errorf("build the %s document of %s: only a %s document carries an item", event, subject, EventNeedsYou)
	case event != EventNeedsYou && event != EventRunDied && taskID == "":
		return Document{}, fmt.Errorf("build the %s document of goal %s: a %s event needs a task", event, goalID, event)
	}
	d := Document{
		Schema: Schema, Event: event, GoalID: goalID, Remote: cfg.Remote, BaseBranch: cfg.BaseBranch,
		StackPosition: 1, SkippedTests: []skiptest.Skip{}, MergeFirst: []MergeFirst{}, Item: item,
	}
	if taskID == "" {
		if _, err := s.GetGoal(ctx, goalID); err != nil {
			return Document{}, fmt.Errorf("build the %s document of goal %s: %w", event, goalID, err)
		}
		return d, nil
	}
	t, err := s.GetTask(ctx, taskID)
	if err != nil {
		return Document{}, fmt.Errorf("build the %s document of %s: %w", event, taskID, err)
	}
	d.GoalID, d.TaskID, d.Title, d.Status, d.Reason = t.GoalID, t.ID, t.Title, t.Status, t.Reason
	br, err := s.GetBranch(ctx, taskID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		// The task never started: it has no branch yet.
	case err != nil:
		return Document{}, fmt.Errorf("build the %s document of %s: load its branch: %w", event, taskID, err)
	default:
		d.HeadSHA = br.HeadSHA
		if br.PublishedRef != "" && br.PublishedSHA != "" {
			d.ReviewBranch, d.HeadSHA = br.PublishedRef, br.PublishedSHA
		}
	}
	if d.MergeFirst, err = mergeFirst(ctx, s, taskID); err != nil {
		return Document{}, err
	}
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return Document{}, fmt.Errorf("read the events of %s: %w", taskID, err)
	}
	if _, err := latest(evs, &d, br); err != nil {
		return Document{}, fmt.Errorf("task %s: %w", taskID, err)
	}
	usage, err := s.TaskUsage(ctx, taskID)
	if err != nil {
		return Document{}, fmt.Errorf("read the cost of %s: %w", taskID, err)
	}
	d.CostUSD = usage.CostUSD
	return d, nil
}

// mergeFirst lists the task's dependencies that are published or landed and have a
// recorded branch, in plan order, with the PR URL their publish or update hook printed.
func mergeFirst(ctx context.Context, s *store.Store, taskID string) ([]MergeFirst, error) {
	deps, err := s.TaskDeps(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the dependencies of %s: %w", taskID, err)
	}
	out := []MergeFirst{}
	seen := map[string]bool{}
	for _, dep := range deps {
		if dep, err = reviewParent(ctx, s, taskID, dep); err != nil {
			return nil, err
		}
		if seen[dep] {
			continue
		}
		seen[dep] = true
		dt, err := s.GetTask(ctx, dep)
		if err != nil {
			return nil, fmt.Errorf("load %s, a dependency of %s: %w", dep, taskID, err)
		}
		if !store.IsPublished(dt.Status) && dt.Status != store.TaskLanded {
			continue
		}
		db, err := s.GetBranch(ctx, dep)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("dependency %s of %s is %s but its branch cannot be loaded: %w", dep, taskID, dt.Status, err)
		}
		ref := db.PublishedRef
		if ref == "" {
			ref = gitx.ReviewPrefix + dep
		}
		url := db.PRURL
		out = append(out, MergeFirst{TaskID: dep, ReviewBranch: ref, PRURL: url, PRNumber: PRNumber(url), Landed: dt.Status == store.TaskLanded})
	}
	return out, nil
}

// reviewParent is the task whose review the task id waits for in place of its dependency dep:
// dep itself, unless dep is neither published nor landed and id is published on the review
// branch of another published task. dep then has no net change, and id is stacked on the
// review below it.
func reviewParent(ctx context.Context, s *store.Store, id, dep string) (string, error) {
	dt, err := s.GetTask(ctx, dep)
	if err != nil {
		return "", fmt.Errorf("load %s, a dependency of %s: %w", dep, id, err)
	}
	if store.IsPublished(dt.Status) || dt.Status == store.TaskLanded {
		return dep, nil
	}
	br, err := s.GetBranch(ctx, id)
	if errors.Is(err, store.ErrNotFound) {
		return dep, nil
	}
	if err != nil {
		return "", fmt.Errorf("load the branch of %s: %w", id, err)
	}
	on, ok := strings.CutPrefix(br.PublishedOnto, gitx.ReviewPrefix)
	if !ok || on == dep {
		return dep, nil
	}
	ot, err := s.GetTask(ctx, on)
	if errors.Is(err, store.ErrNotFound) {
		return dep, nil
	}
	if err != nil {
		return "", fmt.Errorf("load %s, which %s is published on: %w", on, id, err)
	}
	if !store.IsPublished(ot.Status) {
		return dep, nil
	}
	return on, nil
}

// directParent is the dependency a task is stacked on: its only dependency, or for a fan-in
// task the plan's deepest parent (as publish decides). "" when the task has none.
func directParent(ctx context.Context, s *store.Store, id string) (string, error) {
	deps, err := s.TaskDeps(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of %s: %w", id, err)
	}
	switch len(deps) {
	case 0:
		return "", nil
	case 1:
		return deps[0], nil
	}
	goalID, local := store.SplitTaskID(id)
	pl, err := s.GoalGraph(ctx, goalID)
	if err != nil {
		return "", fmt.Errorf("the task graph of goal %s could not be read, so the parent of %s is unknown: %w; check its tasks and dependencies with `mill goal show %s`", goalID, id, err, goalID)
	}
	deepest := pl.DeepestParent(local)
	if deepest == "" {
		return "", fmt.Errorf("goal %s plan has no task %s, so the parent of %s cannot be told", goalID, local, id)
	}
	return store.TaskID(goalID, deepest), nil
}

// latest fills the verifier, gate and skipped tests from the task's newest events of each
// kind, and reports whether it found a verdict. Without a gate event the branch's recorded
// green gate is used.
func latest(evs []store.Event, d *Document, br store.Branch) (bool, error) {
	var verdict, gated, skips bool
	for i := len(evs) - 1; i >= 0 && !(verdict && gated && skips); i-- {
		e := evs[i]
		switch {
		case e.Kind == "task-verdict" && !verdict:
			var v struct {
				Verdict prompt.VerifierOutput `json:"verdict"`
			}
			if err := json.Unmarshal(e.Data, &v); err != nil {
				return false, fmt.Errorf("corrupt task-verdict event %d: %w", e.Seq, err)
			}
			d.Verifier = Verifier{Verdict: v.Verdict.Verdict, Summary: v.Verdict.Summary}
			verdict = true
		case e.Kind == "task-gate" && !gated:
			var g struct {
				Head   string      `json:"head"`
				Result gate.Result `json:"result"`
			}
			if err := json.Unmarshal(e.Data, &g); err != nil {
				return false, fmt.Errorf("corrupt task-gate event %d: %w", e.Seq, err)
			}
			d.Gate = Gate{Passed: g.Result.Passed, SHA: g.Head}
			gated = true
		case (e.Kind == pipeline.SkippedTestsEvent || e.Kind == pipeline.OldSkippedTestsEvent) && !skips:
			var sk struct {
				Skips []skiptest.Skip `json:"skips"`
			}
			if err := json.Unmarshal(e.Data, &sk); err != nil {
				return false, fmt.Errorf("corrupt %s event %d: %w", e.Kind, e.Seq, err)
			}
			if sk.Skips != nil {
				d.SkippedTests = sk.Skips
			}
			skips = true
		}
	}
	if !gated && br.GateSHA != "" {
		d.Gate = Gate{Passed: br.GateSHA == br.HeadSHA, SHA: br.GateSHA}
	}
	return verdict, nil
}
