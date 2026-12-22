package keeper

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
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
// head is its current head and whose CI is green at that head, and which has no marked-ready
// event for that head. A task with an unlanded dependency is never marked ready, so its PR
// stays a draft. A hook that fails is reported and sent again by the next pass.
func (k *keeper) readyForReview(ctx context.Context) error {
	if k.Cfg.Status == "" {
		return nil
	}
	if err := k.restoreNoChangeFixes(ctx); err != nil {
		return err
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
		head, err := k.readyHead(ctx, ts.ID)
		if err != nil {
			return err
		}
		if head == "" {
			continue
		}
		if err := k.claims().WithClaim(ctx, ts.ID, ts.Status, func() error {
			// Read again under the claim: the task may have changed meanwhile.
			if head, err := k.readyHead(ctx, ts.ID); err != nil || head == "" {
				return err
			}
			return k.readySend(ctx, ts.ID)
		}); err != nil {
			return err
		}
	}
	return nil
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

// readyHead returns the head of task id that is to be marked ready, or "" when there is none:
// the task is not ci-green, a dependency has not landed, its published head is not its
// current head or its PR does not target the base, or the head was marked ready already.
func (k *keeper) readyHead(ctx context.Context, id string) (string, error) {
	t, err := k.Store.GetTask(ctx, id)
	if err != nil {
		return "", fmt.Errorf("load %s to check whether it is ready for review: %w", id, err)
	}
	if t.Status != store.TaskCIGreen {
		return "", nil
	}
	br, err := k.Store.GetBranch(ctx, id)
	if err != nil {
		return "", fmt.Errorf("load the branch of %s to check whether it is ready for review: %w", id, err)
	}
	if br.PublishedSHA == "" || br.HeadSHA == "" || br.PublishedOnto != k.Cfg.BaseBranch {
		return "", nil
	}
	// The published commit is rebuilt on its base, so it never is the head itself: it is the
	// head's when it has the head's tree.
	pubTree, err := gitx.TreeOf(ctx, k.Paths.Root, br.PublishedSHA)
	if err != nil {
		return "", fmt.Errorf("read the tree of the published commit of %s: %w", id, err)
	}
	headTree, err := gitx.TreeOf(ctx, k.Paths.Root, br.HeadSHA)
	if err != nil {
		return "", fmt.Errorf("read the tree of the head of %s: %w", id, err)
	}
	if pubTree != headTree {
		return "", nil
	}
	deps, err := k.Store.TaskDeps(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the dependencies of %s: %w", id, err)
	}
	for _, d := range deps {
		dt, err := k.Store.GetTask(ctx, d)
		if err != nil {
			return "", fmt.Errorf("load %s, a dependency of %s: %w", d, id, err)
		}
		if dt.Status != store.TaskLanded {
			return "", nil
		}
	}
	evs, err := k.Store.TaskEvents(ctx, id)
	if err != nil {
		return "", fmt.Errorf("read the events of %s to see whether it was marked ready: %w", id, err)
	}
	for _, ev := range evs {
		if ev.Kind != MarkedReadyEvent {
			continue
		}
		var d struct {
			Head string `json:"head"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return "", fmt.Errorf("%s: corrupt %s event %d: %w; check the mill database", id, MarkedReadyEvent, ev.Seq, err)
		}
		if d.Head == br.PublishedSHA {
			return "", nil
		}
	}
	return br.PublishedSHA, nil
}

// readySend runs the status hook with the ready event for the claimed task id, records the
// marked-ready event when it succeeded and reports it.
func (k *keeper) readySend(ctx context.Context, id string) error {
	if err := k.claims().Activity(ctx, id, "mark ready for review"); err != nil {
		return err
	}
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
		if _, err := k.Store.AppendEvent(ctx, MarkedReadyEvent, goalID, id, map[string]string{"head": doc.HeadSHA}); err != nil {
			return fmt.Errorf("record that %s was marked ready at %s: %w", id, doc.HeadSHA, err)
		}
		rh.OK = true
		k.claims().Logf("%s: marked ready for review at %s (green, its base landed)", id, doc.HeadSHA)
	}
	return nil
}
