package pipeline

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// StackedEvent is the kind of the event recording that a task was stacked on a sibling of
// its goal: the sibling became its dependency instead of the attempt counting as failed.
const StackedEvent = "task-stacked"

// stackAttemptKinds are the event kinds an attempt records; the task's next run starts with a
// gate-only attempt when the latest of them is StackedEvent.
var stackAttemptKinds = []string{StackedEvent, "attempt-findings", "task-gate", "task-verdict", "owns-outside"}

// stackPending reports whether the latest attempt event of the task is StackedEvent: its run
// then starts with a gate-only attempt at the current head.
func (p *Pipeline) stackPending(ctx context.Context, taskID string) (bool, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return false, fmt.Errorf("read the events of %s to find whether it was stacked on a sibling: %w", taskID, err)
	}
	for i := len(evs) - 1; i >= 0; i-- {
		if slices.Contains(stackAttemptKinds, evs[i].Kind) {
			return evs[i].Kind == StackedEvent, nil
		}
	}
	return false, nil
}

// stackSibling returns the one sibling S of t that owns every file in files, when t may stack
// on it: S is another task of t's goal, not dropped, neither depending on t nor already a
// dependency of t (directly or transitively), and no other task of the goal, t included, owns
// any of the files. ok is false otherwise.
func (p *Pipeline) stackSibling(ctx context.Context, t store.Task, files []string) (store.Task, bool, error) {
	if t.GoalID == "" || len(files) == 0 {
		return store.Task{}, false, nil
	}
	tasks, err := p.Store.GoalTasks(ctx, t.GoalID)
	if err != nil {
		return store.Task{}, false, fmt.Errorf("list the tasks of goal %s to find the sibling %s may stack on: %w", t.GoalID, t.ID, err)
	}
	var sib store.Task
	for _, f := range files {
		var owners []store.Task
		for _, s := range tasks {
			if ownsFile(s, f) {
				owners = append(owners, s)
			}
		}
		if len(owners) != 1 || owners[0].ID == t.ID || (sib.ID != "" && owners[0].ID != sib.ID) {
			return store.Task{}, false, nil
		}
		sib = owners[0]
	}
	return p.stackAllowed(ctx, t, sib, tasks)
}

// stackAllowed reports whether t may stack on its sibling s; tasks are the goal's tasks.
func (p *Pipeline) stackAllowed(ctx context.Context, t, s store.Task, tasks []store.Task) (store.Task, bool, error) {
	if s.ID == "" || s.ID == t.ID || s.GoalID != t.GoalID || s.Status == store.TaskDropped {
		return store.Task{}, false, nil
	}
	dependents, err := p.dependents(ctx, t.ID, tasks)
	if err != nil {
		return store.Task{}, false, err
	}
	dependencies, err := p.dependencies(ctx, t.ID)
	if err != nil {
		return store.Task{}, false, err
	}
	if dependents[s.ID] || dependencies[s.ID] {
		return store.Task{}, false, nil
	}
	return s, true, nil
}

// stackGate returns the sibling t stacks on after a failed gate that triage did not clear:
// every failing test of every failing command is located (testFiles) in a file one sibling
// owns. tests lists those tests and files their files. ok is false when any failing command
// has no located failing tests.
func (p *Pipeline) stackGate(ctx context.Context, t store.Task, dir string, tr triageResult) (s store.Task, tests, files []string, ok bool, err error) {
	if t.GoalID == "" {
		return store.Task{}, nil, nil, false, nil
	}
	failing := 0
	for i, c := range tr.gate.Commands {
		if c.Passed() || c.Skipped {
			continue
		}
		failing++
		names, found := tr.realTests[i]
		if !found {
			var ferr error
			names, found, ferr = gate.FailedTests(c)
			if ferr != nil || !found {
				return store.Task{}, nil, nil, false, nil
			}
		}
		where, located := testFiles(ctx, dir, c, names)
		if !located {
			return store.Task{}, nil, nil, false, nil
		}
		for _, n := range names {
			tests = append(tests, n)
			files = append(files, where[n])
		}
	}
	if failing == 0 {
		return store.Task{}, nil, nil, false, nil
	}
	slices.Sort(tests)
	tests = slices.Compact(tests)
	slices.Sort(files)
	files = slices.Compact(files)
	s, ok, err = p.stackSibling(ctx, t, files)
	return s, tests, files, ok, err
}

// stackOwns returns the sibling t stacks on when the owns check refuses attempt n only for
// files that one sibling owns: refusable are the changed files outside t's owns that no
// request names, owners their owners (siblingOwners). files lists the sibling's files.
func (p *Pipeline) stackOwns(ctx context.Context, t store.Task, refusable []string, owners map[string][]string) (s store.Task, files []string, ok bool, err error) {
	if t.GoalID == "" {
		return store.Task{}, nil, false, nil
	}
	id := ""
	for _, f := range refusable {
		ids, owned := owners[f]
		if !owned {
			if p.Cfg.OwnsPolicy == "enforce" {
				// Refused for a file no sibling owns too.
				return store.Task{}, nil, false, nil
			}
			continue
		}
		if len(ids) != 1 || (id != "" && ids[0] != id) {
			return store.Task{}, nil, false, nil
		}
		id = ids[0]
		files = append(files, f)
	}
	if id == "" {
		return store.Task{}, nil, false, nil
	}
	tasks, err := p.Store.GoalTasks(ctx, t.GoalID)
	if err != nil {
		return store.Task{}, nil, false, fmt.Errorf("list the tasks of goal %s to find the sibling %s may stack on: %w", t.GoalID, t.ID, err)
	}
	for _, sib := range tasks {
		if sib.ID == id {
			s, ok, err = p.stackAllowed(ctx, t, sib, tasks)
			return s, files, ok, err
		}
	}
	return store.Task{}, nil, false, nil
}

// The decisions stackOwnsDecision returns, recorded under "stack" in the owns-outside event.
const (
	StackConflict          = "conflict"
	StackClean             = "clean"
	StackSiblingNotStarted = "sibling-not-started"
)

// stackOwnsDecision decides with a test merge whether t, whose branch is br and whose attempt
// started at startSHA, stacks on its sibling s: StackSiblingNotStarted when s has no branch or
// no commits of its own, otherwise StackConflict or StackClean as merging the head of s with
// the head of br (git merge-tree, no worktree, index or ref touched) conflicts or not. A
// failure of the check is returned, never taken as clean.
func (p *Pipeline) stackOwnsDecision(ctx context.Context, t store.Task, br store.Branch, startSHA string, s store.Task) (string, error) {
	sb, err := p.Store.GetBranch(ctx, s.ID)
	if errors.Is(err, store.ErrNotFound) {
		return StackSiblingNotStarted, nil
	}
	if err != nil {
		return "", fmt.Errorf("read the branch of sibling %s to decide whether %s stacks on it: %w", s.ID, t.ID, err)
	}
	if sb.HeadSHA == "" {
		return StackSiblingNotStarted, nil
	}
	dir := br.Worktree
	if dir == "" {
		dir = p.Paths.Root
	}
	behind, err := gitx.IsAncestor(ctx, dir, sb.HeadSHA, startSHA)
	if err != nil {
		return "", fmt.Errorf("find whether the head %s of sibling %s is in the starting point %s of %s, to decide whether %s stacks on it: %w", strx.ShortN(sb.HeadSHA, 10), s.ID, strx.ShortN(startSHA, 10), t.ID, t.ID, err)
	}
	if behind {
		return StackSiblingNotStarted, nil
	}
	conflicts, err := gitx.MergeConflicts(ctx, dir, sb.HeadSHA, br.HeadSHA)
	if err != nil {
		return "", fmt.Errorf("test-merge the head %s of sibling %s with the head %s of %s, to decide whether %s stacks on it: %w", strx.ShortN(sb.HeadSHA, 10), s.ID, strx.ShortN(br.HeadSHA, 10), t.ID, t.ID, err)
	}
	if len(conflicts) > 0 {
		return StackConflict, nil
	}
	return StackClean, nil
}

// stackRestore restores files in the worktree of br to startSHA (deleting those startSHA does
// not have) and commits that for attempt n, so that the branch leaves the sibling's files alone.
func (p *Pipeline) stackRestore(ctx context.Context, t store.Task, br *store.Branch, startSHA string, n int, sib string, files []string) error {
	lctx, unlock, err := gitx.LockWorktree(ctx, br.Worktree)
	if err != nil {
		return fmt.Errorf("restore the files task %s owns in %s: %w", sib, br.Worktree, err)
	}
	defer unlock()
	for _, f := range files {
		at, err := gitx.Run(lctx, br.Worktree, "--literal-pathspecs", "ls-tree", "--name-only", startSHA, "--", f)
		if err != nil {
			return fmt.Errorf("find whether %s exists at the starting point %s: %w", f, strx.ShortN(startSHA, 10), err)
		}
		if strings.TrimSpace(at) != "" {
			if _, err := gitx.Run(lctx, br.Worktree, "--literal-pathspecs", "checkout", startSHA, "--", f); err != nil {
				return fmt.Errorf("restore %s to the starting point %s: %w", f, strx.ShortN(startSHA, 10), err)
			}
			continue
		}
		if err := os.Remove(filepath.Join(br.Worktree, filepath.FromSlash(f))); err != nil && !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("delete %s, which the starting point %s does not have: %w", f, strx.ShortN(startSHA, 10), err)
		}
	}
	msg := fmt.Sprintf("mill: %s attempt %d: restore the files task %s owns\n\n%s\n\nMill-Task: %s\nMill-Attempt: %d\n", t.ID, n, sib, strings.Join(files, "\n"), t.ID, n)
	head, changed, err := commitWorktree(lctx, br.Worktree, msg)
	if err != nil {
		return fmt.Errorf("commit the restored files task %s owns: %w", sib, err)
	}
	if changed {
		br.HeadSHA = head
		if err := p.Store.SaveBranch(ctx, *br); err != nil {
			return err
		}
	}
	return nil
}

// stack ends the run of t in attempt n by stacking it on its sibling s instead of counting the
// attempt as failed: s becomes a dependency, a StackedEvent is recorded and the task goes back
// to pending. cause is "gate" (items are the failing tests) or "owns" (items are the files).
func (p *Pipeline) stack(ctx context.Context, t store.Task, n int, s store.Task, cause string, items []string, reason string, out Outcome) (Outcome, error) {
	status := "stacked on " + s.ID + ": waiting for it to be verified"
	if store.Done(s.Status) {
		status = "stacked on " + s.ID + ": rebasing onto it"
	}
	// Pending first: dependencies can only be added to a task that is not running.
	if err := p.endStatus(ctx, t.ID, store.TaskPending, "", status); err != nil {
		return out, err
	}
	if err := p.Store.AddTaskDeps(ctx, t.ID, []string{s.ID}); err != nil {
		return out, fmt.Errorf("stack %s on %s: %w", t.ID, s.ID, err)
	}
	key := "tests"
	if cause == "owns" {
		key = "files"
	}
	if _, err := p.Store.AppendEvent(ctx, StackedEvent, "", t.ID, map[string]any{"attempt": n, "sibling": s.ID, "cause": cause, key: items, "reason": reason}); err != nil {
		return out, fmt.Errorf("record that %s was stacked on %s: %w", t.ID, s.ID, err)
	}
	p.logf("%s a%d stack     onto %s: %s", t.ID, n, s.ID, reason)
	out.Status, out.Reason, out.Stacked = store.TaskPending, status, s.ID
	return out, nil
}
