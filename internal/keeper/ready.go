package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/overlap"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// MarkedReadyEvent is the task event recorded once the ready event was sent for a head.
const MarkedReadyEvent = "marked-ready"

// ReadyHook is a ready event the pass sent to the status hook for a published task.
type ReadyHook struct {
	TaskID string
	// HeadSHA is the published head the event was sent for.
	HeadSHA string
	OK      bool
	// Reason is why the hook failed; empty when OK.
	Reason string
}

// readyForReview sends the status hook the ready event (hook.EventReady) for every published
// task whose dependencies have all landed (its PR targets the base branch), whose published
// commit has the tree of its current head and whose CI is green at that commit, and which has
// no marked-ready event for that commit. A task marked ready becomes mergeable. A ci-green task
// that has such an event already becomes mergeable without another ready event. A task with an
// unlanded dependency is never marked ready, so its PR stays a draft. A hook that fails is
// reported and sent again by the next pass.
// A ci-green or mergeable task whose published tree differs from its head's is re-published
// instead, so that its PR does not stay at a commit that is not its head; a re-publish that
// fails is reported and tried again by the next pass. Every other skip of a ci-green or
// mergeable task is logged with its reason once per published commit.
func (k *keeper) readyForReview(ctx context.Context) error {
	if k.Cfg.Status == "" {
		return nil
	}
	tasks, err := k.Store.PublishedSummaries(ctx)
	if err != nil {
		return fmt.Errorf("list the published tasks to mark the green ones ready for review: %w", err)
	}
	for _, ts := range tasks {
		if g, _ := store.SplitTaskID(ts.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if len(k.Tasks) > 0 && !slices.Contains(k.Tasks, ts.ID) {
			continue
		}
		rc, err := k.readyCheck(ctx, ts.ID)
		if err != nil {
			return err
		}
		// SetWait writes only when the value changes; a zero wait clears one that no longer holds.
		if err := k.Store.SetWait(ctx, ts.ID, rc.wait); err != nil {
			return fmt.Errorf("record what %s waits for: %w; the next pass will retry it", ts.ID, err)
		}
		if rc.skip != "" {
			k.logReadySkip(ts.ID, rc.published, rc.skip)
		}
		if rc.marked {
			// No claim is needed: the store checks the status and the published head itself.
			changed, err := k.Store.MarkReady(ctx, ts.ID, rc.published)
			if err != nil {
				return fmt.Errorf("make %s mergeable, which was marked ready at %s: %w; the next pass will retry it", ts.ID, rc.published, err)
			}
			if changed {
				k.claims().Logf("%s: mergeable: already marked ready for review at %s", ts.ID, strx.Short(rc.published))
			}
			continue
		}
		if rc.head == "" && (!rc.republish || k.ciOnly) {
			continue
		}
		if k.ciOnly && rc.head != "" {
			sent, err := k.readyDuringCombined(ctx, ts.ID, rc.head)
			if err != nil {
				return err
			}
			if sent {
				continue
			}
		}
		if err := k.withClaim(ctx, ts.ID, ts.Status, func() error {
			// Read again under the claim: the task may have changed meanwhile.
			rc, err := k.readyCheck(ctx, ts.ID)
			if err != nil {
				return err
			}
			switch {
			case rc.republish && k.ciOnly:
				return nil // a CI pass publishes nothing: the next Pass re-publishes it
			case rc.republish:
				k.claims().Logf("%s: published tree differs from head %s; re-publishing", ts.ID, strx.Short(rc.headSHA))
				if err := k.skipGone(ts.ID, k.republish(ctx, ts.ID)); err != nil {
					k.claims().Logf("%s: re-publishing failed: %v; it is tried again in the next pass", ts.ID, err)
				}
				return nil
			case rc.head != "":
				return k.readySend(ctx, ts.ID, rc.head)
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// readySkips is the last skip of a green task readyForReview logged, by repository and task,
// so that a skip is logged once per published commit and reason, not on every pass.
var readySkips = struct {
	sync.Mutex
	m map[[2]string]string
}{m: map[[2]string]string{}}

// logReadySkip logs that green task id at published commit published is not marked ready for
// reason, unless the last skip logged for it was the same.
func (k *keeper) logReadySkip(id, published, reason string) {
	key, val := [2]string{k.Paths.Root, id}, published+"\x00"+reason
	readySkips.Lock()
	same := readySkips.m[key] == val
	readySkips.m[key] = val
	readySkips.Unlock()
	if !same {
		k.claims().Logf("%s: not marked ready for review at %s: %s", id, strx.Short(published), reason)
	}
}

// restoreNoChangeFixes puts back as published every approved verified task that a CI fix sent
// back and whose fix changed nothing: its head has the tree of its published commit, so the
// publish leaves it at that commit (already published with no new changes), and nothing else
// would ever make it published again. Its CI is then read again at that commit, which makes it
// ci-green when CI passes there, so that it is marked ready like any green PR and does not stay
// a draft because of the red recorded before the fix.
func (k *keeper) restoreNoChangeFixes(ctx context.Context) error {
	tasks, err := k.Store.TaskSummaries(ctx, store.TaskVerified)
	if err != nil {
		return fmt.Errorf("list the verified tasks to find the ones a CI fix left at their published commit: %w", err)
	}
	for _, ts := range tasks {
		if g, _ := store.SplitTaskID(ts.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if len(k.Tasks) > 0 && !slices.Contains(k.Tasks, ts.ID) {
			continue
		}
		if ok, err := k.noChangeFix(ctx, ts.ID); err != nil || !ok {
			if err != nil {
				return err
			}
			continue
		}
		if err := k.withClaim(ctx, ts.ID, ts.Status, func() error {
			// Read again under the claim: the task may have changed meanwhile.
			if ok, err := k.noChangeFix(ctx, ts.ID); err != nil || !ok {
				return err
			}
			br, err := k.Store.GetBranch(ctx, ts.ID)
			if err != nil {
				return fmt.Errorf("load the branch of %s to put it back as published: %w", ts.ID, err)
			}
			if err := k.Store.SetTaskStatus(ctx, ts.ID, store.TaskPublished, "", ""); err != nil {
				return fmt.Errorf("put %s back as published at %s after its CI fix changed nothing: %w", ts.ID, br.PublishedSHA, err)
			}
			k.claims().Logf("%s: the CI fix changed nothing; still published at %s, reading its CI again", ts.ID, strx.Short(br.PublishedSHA))
			st, _, ok, err := k.ciReadNow(ctx, ts.ID)
			if err != nil {
				return err
			}
			if ok {
				k.claims().Logf("%s: CI %s at %s", ts.ID, st.State, strx.Short(br.PublishedSHA))
			}
			return nil
		}); err != nil {
			return err
		}
	}
	return nil
}

// noChangeFix reports whether task id is verified and approved, was sent back by a CI fix of
// its published commit and holds nothing new: its head has the tree of that commit.
func (k *keeper) noChangeFix(ctx context.Context, id string) (bool, error) {
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load %s to check whether its CI fix changed nothing: %w", id, err)
	}
	if t.Status != store.TaskVerified || !t.Approved {
		return false, nil
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return false, fmt.Errorf("load the branch of %s to check whether its CI fix changed nothing: %w", id, err)
	}
	if br.PublishedSHA == "" || br.PublishedRef == "" || br.HeadSHA == "" {
		return false, nil
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return false, fmt.Errorf("read the events of %s to see whether a CI fix sent it back: %w", id, err)
	}
	fixed := false
	for _, ev := range evs {
		if ev.Kind != CIFixStartedEvent {
			continue
		}
		var d struct {
			SHA string `json:"sha"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return false, fmt.Errorf("corrupt %s event %d of %s: %w; check the mill database", ev.Kind, ev.Seq, id, err)
		}
		fixed = fixed || d.SHA == br.PublishedSHA
	}
	if !fixed {
		return false, nil
	}
	pubTree, err := gitx.TreeOf(ctx, k.Paths.Root, br.PublishedSHA)
	if err != nil {
		return false, fmt.Errorf("read the tree of the published commit of %s: %w", id, err)
	}
	headTree, err := gitx.TreeOf(ctx, k.Paths.Root, br.HeadSHA)
	if err != nil {
		return false, fmt.Errorf("read the tree of the head of %s: %w", id, err)
	}
	return pubTree == headTree, nil
}

// readyState is what readyForReview does with a published task.
type readyState struct {
	// head is the published commit to mark ready; "" when there is none.
	head string
	// republish is set when the task is to be re-published: it is ci-green or mergeable, its PR
	// targets the base, every dependency landed and its published tree differs from its head's.
	republish bool
	// marked is set when the task is still ci-green but has a marked-ready event for its
	// published commit: it becomes mergeable without another ready event.
	marked bool
	// published and headSHA are the task's published commit and head.
	published, headSHA string
	// skip is why a ci-green or mergeable task is left as it is; "" otherwise.
	skip string
	// wait is what the task waits on when it waits for a combined check or for the re-gate of
	// its head; zero otherwise. skip is its Text then.
	wait store.Wait
}

// readyCheck reads what readyForReview does with task id: mark its published commit ready,
// re-publish it, make it mergeable when that commit was marked ready before, or nothing, with the
// reason when the task is ci-green or mergeable.
func (k *keeper) readyCheck(ctx context.Context, id string) (readyState, error) {
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return readyState{}, fmt.Errorf("load %s to check whether it is ready for review: %w", id, err)
	}
	if t.Status != store.TaskCIGreen && t.Status != store.TaskMergeable {
		return readyState{}, nil
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return readyState{}, fmt.Errorf("load the branch of %s to check whether it is ready for review: %w", id, err)
	}
	rs := readyState{published: br.PublishedSHA, headSHA: br.HeadSHA}
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return readyState{}, fmt.Errorf("read the dependencies of %s: %w", id, err)
	}
	for _, d := range deps {
		dt, err := k.Store.GetTask(ctx, d)
		if err != nil {
			return readyState{}, fmt.Errorf("load %s, a dependency of %s: %w", d, id, err)
		}
		if dt.Status != store.TaskLanded {
			rs.skip = fmt.Sprintf("waits for %s to land", d)
			return rs, nil
		}
	}
	if br.PublishedOnto != k.Cfg.BaseBranch {
		rs.skip = fmt.Sprintf("its PR targets %s, not the base branch %s", br.PublishedOnto, k.Cfg.BaseBranch)
		return rs, nil
	}
	if br.PublishedSHA == "" || br.HeadSHA == "" {
		rs.skip = "no published commit or head is recorded"
		return rs, nil
	}
	// The published commit is rebuilt on its base, so it never is the head itself: it is the
	// head's when it has the head's tree.
	pubTree, err := gitx.TreeOf(ctx, k.Paths.Root, br.PublishedSHA)
	if err != nil {
		return readyState{}, fmt.Errorf("read the tree of the published commit of %s: %w", id, err)
	}
	headTree, err := gitx.TreeOf(ctx, k.Paths.Root, br.HeadSHA)
	if err != nil {
		return readyState{}, fmt.Errorf("read the tree of the head of %s: %w", id, err)
	}
	if pubTree != headTree {
		// A head the keeper re-gates as a gate command is re-published on that command's end
		// (endedGates), not here: re-publishing it now would publish an ungated head.
		if pending, err := k.regateAtHead(ctx, id, br.HeadSHA, br.GateSHA); err != nil {
			return readyState{}, err
		} else if pending {
			gate, err := k.activeGate(ctx, id, br.HeadSHA)
			if err != nil {
				return readyState{}, err
			}
			rs.wait = store.Wait{Kind: store.WaitCommand, For: store.CommandGate, Head: br.HeadSHA}
			if gate.ID != 0 {
				rs.wait.Ref = strconv.FormatInt(gate.ID, 10)
			}
			rs.skip = rs.wait.Text()
			return rs, nil
		}
		// A head that differs from its published commit may still be published: the published
		// commit is the head's net change on the current base (a fan-in whose head merged a
		// dependency onto the old base, say), which is what publish would build now.
		t, err := k.Store.GetTask(ctx, id)
		if err != nil {
			return readyState{}, fmt.Errorf("load %s to check whether its published commit is up to date: %w", id, err)
		}
		ok, err := publish.PublishedUpToDate(ctx, k.claims().PublishOptions(id), t, br)
		var refused *publish.RefusedError
		switch {
		case errors.As(err, &refused):
			// Publish refuses what it cannot build yet; re-publishing reports why.
			rs.republish = true
			return rs, nil
		case err != nil:
			rs.skip = fmt.Sprintf("its published tree differs from head %s and whether the published commit is up to date is unknown: %v", strx.Short(br.HeadSHA), err)
			return rs, nil
		case !ok:
			rs.republish = true
			return rs, nil
		}
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return readyState{}, fmt.Errorf("read the events of %s to see whether it was marked ready: %w", id, err)
	}
	for _, ev := range evs {
		if ev.Kind != MarkedReadyEvent {
			continue
		}
		var d struct {
			Head string `json:"head"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return readyState{}, fmt.Errorf("%s: corrupt %s event %d: %w; check the mill database", id, MarkedReadyEvent, ev.Seq, err)
		}
		if d.Head == br.PublishedSHA {
			if t.Status == store.TaskCIGreen {
				rs.marked = true
			} else {
				rs.skip = "already marked ready"
			}
			return rs, nil
		}
	}
	wait, err := k.combinedWait(ctx, id, br)
	if err != nil {
		return readyState{}, err
	}
	if !wait.IsZero() {
		rs.skip = wait.Text()
		rs.wait = wait
		return rs, nil
	}
	rs.head = br.PublishedSHA
	return rs, nil
}

// combinedWait returns the combined wait of green task id, whose branch is br, when it waits
// for a combined check: it shares changed paths (overlap.Shared, each side read from its merge
// base with the base tip) with the ready branch (verified or published, gated at its head as
// gatedAtHead decides) of a task of another goal, and no green combined check covers id and
// those tasks at their current heads on the current base tip. A ready branch the combined check
// leaves out (leaveOutUnmoved: its parent landed and it is not yet moved onto the base) is not
// counted; once moved it is counted again. It returns the zero wait when nothing of another goal
// overlaps or such a check covers them.
func (k *keeper) combinedWait(ctx context.Context, id string, br store.Branch) (store.Wait, error) {
	found, err := k.otherGoalsReady(ctx, id)
	if err != nil || len(found) == 0 {
		return store.Wait{}, err
	}
	quiet := k.Options
	quiet.Out = nil // nothing is logged here
	kept, _, err := leaveOutUnmoved(ctx, quiet, found)
	if err != nil {
		return store.Wait{}, fmt.Errorf("decide which ready branches of other goals the combined check covers for %s: %w", id, err)
	}
	if len(kept) == 0 {
		return store.Wait{}, nil
	}
	base, err := gitx.RevParse(ctx, k.Paths.Root, "refs/remotes/"+k.upstream)
	if err != nil {
		return store.Wait{}, fmt.Errorf("read the tip of %s to check whether %s overlaps the ready branches of other goals: %w; run `git fetch` and try again", k.upstream, id, err)
	}
	own, err := k.changedFromBase(ctx, base, br.HeadSHA)
	if err != nil {
		return store.Wait{}, fmt.Errorf("list the paths %s changes: %w", id, err)
	}
	heads := map[string]string{id: br.HeadSHA}
	var ids []string
	path := ""
	for _, r := range kept {
		o := r.br
		paths, err := k.changedFromBase(ctx, base, o.HeadSHA)
		if err != nil {
			return store.Wait{}, fmt.Errorf("list the paths %s changes to check whether it overlaps %s: %w", o.TaskID, id, err)
		}
		shared := overlap.Shared(own, paths)
		if len(shared) == 0 {
			continue
		}
		heads[o.TaskID] = o.HeadSHA
		ids = append(ids, o.TaskID)
		if path == "" {
			path = sharedFile(shared, own)
		}
	}
	if len(ids) == 0 {
		return store.Wait{}, nil
	}
	ok, err := k.Store.GreenCombinedCovers(ctx, heads, base)
	if err != nil {
		return store.Wait{}, fmt.Errorf("check whether a green combined check covers %s with %s: %w", id, strings.Join(ids, ", "), err)
	}
	if ok {
		return store.Wait{}, nil
	}
	return store.Wait{Kind: store.WaitCombined, Tasks: ids, Head: br.HeadSHA, Base: base, Detail: path}, nil
}

// sharedFile returns the first of shared that is a file own changes, or shared[0] when both
// sides share only directories: a file names the overlap more precisely than its directory.
func sharedFile(shared, own []string) string {
	for _, p := range shared {
		if slices.Contains(own, p) {
			return p
		}
	}
	return shared[0]
}

// otherGoalsReady returns, sorted by task id, the branches of the tasks of goals other than
// id's, not landed, that are verified or published and gated at their heads (gatedAtHead), with
// their tasks.
func (k *keeper) otherGoalsReady(ctx context.Context, id string) ([]readyBranch, error) {
	goalID, _ := store.SplitTaskID(id)
	goals, err := k.Store.ListGoals(ctx)
	if err != nil {
		return nil, fmt.Errorf("list the goals to find ready branches that overlap %s: %w", id, err)
	}
	var out []readyBranch
	for _, g := range goals {
		if g.ID == goalID || g.Status == store.GoalLanded {
			continue
		}
		tasks, err := k.Store.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, fmt.Errorf("list the tasks of goal %s to find ready branches that overlap %s: %w", g.ID, id, err)
		}
		for _, t := range tasks {
			if t.Status != store.TaskVerified && !store.IsPublished(t.Status) {
				continue
			}
			br, err := k.Store.GetBranch(ctx, t.ID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("task %s is %s but its branch cannot be loaded: %w", t.ID, t.Status, err)
			}
			if ok, err := gatedAtHead(ctx, k.Paths.Root, t, br); err != nil {
				return nil, err
			} else if !ok {
				continue
			}
			out = append(out, readyBranch{task: t, br: br})
		}
	}
	slices.SortFunc(out, func(a, b readyBranch) int { return strings.Compare(a.task.ID, b.task.ID) })
	return out, nil
}

// changedFromBase lists the paths head changes since its merge base with base.
func (k *keeper) changedFromBase(ctx context.Context, base, head string) ([]string, error) {
	mb, err := gitx.Run(ctx, k.Paths.Root, "merge-base", base, head)
	if err != nil {
		return nil, fmt.Errorf("find the common ancestor of %s and %s: %w", strx.Short(base), strx.Short(head), err)
	}
	return overlap.Paths(ctx, k.Paths.Root, mb, head)
}

// readySend runs the status hook with the ready event for the claimed task id at its published
// commit head, makes the task mergeable and records the marked-ready event (store.MarkReady) when
// it succeeded and reports it. A task whose published commit is no longer head (re-published
// since its green CI status was read) is not marked ready: the next pass checks it at its new
// commit.
func (k *keeper) readySend(ctx context.Context, id, head string) error {
	if err := k.claims().Activity(ctx, id, "mark ready for review"); err != nil {
		return err
	}
	return k.readyHook(ctx, id, head)
}

// readyDuringCombined marks green task id ready at its published commit head, as readySend
// does, while a combined check holds the task's claim, and reports whether it did so. Only a
// CI pass does this: marking a PR ready changes no branch, and readyHook refuses to send the
// event when the published commit moved since its CI status was read, so the combined check's
// claim, which keeps the branches unchanged, need not hold the ready event back. A task claimed
// for anything else is left to withClaim.
func (k *keeper) readyDuringCombined(ctx context.Context, id, head string) (bool, error) {
	claims, err := k.Store.ClaimedTasks(ctx)
	if err != nil {
		return false, fmt.Errorf("read the claim on %s to mark it ready for review: %w", id, err)
	}
	c, ok := claims[id]
	if !ok || !strings.HasSuffix(c.Activity, ": combined check") {
		return false, nil
	}
	return true, k.readyHook(ctx, id, head)
}

// readyHook sends the ready event for task id at its published commit head; see readySend.
func (k *keeper) readyHook(ctx context.Context, id, head string) error {
	rh := ReadyHook{TaskID: id}
	defer func() { k.res.ReadyHooks = append(k.res.ReadyHooks, rh) }()
	fail := func(reason string) {
		rh.Reason = reason
		k.claims().Logf("%s: the PR was not marked ready for review: %s; it is sent again in the next pass", id, reason)
	}
	goalID, _ := store.SplitTaskID(id)
	doc, err := hook.Build(ctx, k.Store, k.Cfg, k.Paths.Root, id, hook.EventReady, "")
	if err != nil {
		fail(err.Error())
		return nil
	}
	if doc.HeadSHA != head {
		k.claims().Logf("%s: not marked ready for review: its published commit moved from %s to %s since its CI status was read; checked again in the next pass", id, strx.Short(head), strx.Short(doc.HeadSHA))
		return nil
	}
	rh.HeadSHA = doc.HeadSHA
	r := hook.Runner{Store: k.Store, Cfg: k.Cfg, Root: k.Paths.Root, Stderr: k.Stderr, Now: k.Now}
	res, err := r.Run(ctx, hook.EventReady, goalID, id, doc)
	switch {
	case err != nil:
		fail(err.Error())
	case res.Skipped:
		fail("the status hook is not configured; set `status` in .mill/config.toml")
	case res.Failed():
		reason := fmt.Sprintf("exit %d: %s", res.ExitCode, res.Tail)
		if res.TimedOut {
			reason = fmt.Sprintf("timed out after %s: %s", k.Cfg.HookTimeout.Duration, res.Tail)
		}
		fail(reason)
	default:
		if _, err := k.Store.MarkReady(ctx, id, doc.HeadSHA); err != nil {
			return fmt.Errorf("record that %s was marked ready at %s: %w", id, doc.HeadSHA, err)
		}
		rh.OK = true
		k.claims().Logf("%s: marked ready for review at %s (green, its base landed)", id, doc.HeadSHA)
	}
	return nil
}
