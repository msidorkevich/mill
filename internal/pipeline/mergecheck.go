package pipeline

import (
	"context"
	"errors"
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/integrate"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// OutcomeReopened is the Outcome status of a run whose task passed its verifier and was then
// sent back to pending by the merge check: the run reported a result, so a scheduler runs it
// again.
const OutcomeReopened = "reopened"

// MergeCheckFailedEvent is the kind of the event recorded when the merge check sends a task
// back to pending.
const MergeCheckFailedEvent = "merge-check-failed"

// errMergeCheckInterrupted marks a merge check that stopped because its context was cancelled,
// while it waited for a gate slot or ran: the task is blocked, not failed, and resumes at the
// merge check.
var errMergeCheckInterrupted = errors.New("merge check interrupted")

// mergeLeftovers records the leftover processes of a merge check run for gate.Check; a
// failure to record is only a warning.
type mergeLeftovers struct {
	p      *Pipeline
	taskID string
}

func (r mergeLeftovers) RecordLeftovers(ctx context.Context, _ string, g gate.Result) error {
	r.p.logGateRunLeftovers(ctx, r.taskID, "merge check", g)
	return nil
}

// mergeSibling is a verified, unlanded task of the same goal whose changes the merge check
// merges with the task just verified.
type mergeSibling struct {
	id     string
	branch string
	checks []string // the sibling task's checks, from its stored task spec
}

// mergeClash is one reason the merge check failed: a merge conflict (files) or a failed
// merge check command (cmd: merge_check_cmd or a task check).
type mergeClash struct {
	siblings []string
	files    []string        // conflicting files, when a merge conflicted
	cmd      *gate.CmdResult // the failed command, when the merge succeeded
}

// mergeCheck runs merge_check_cmd (and, with merge_check_task_checks, the task checks of the
// merged tasks) on the task just verified (at br.HeadSHA, attempt n) merged with every sibling
// that shares a directory with it, in a throwaway worktree and a gate slot. When the merge or a
// command fails it finds the clashing sibling(s), sends the task back to pending with findings
// naming them and returns reopened. It does nothing when there are no such siblings, or when
// merge_check_cmd is empty and merge_check_task_checks is off. An error caused by ctx being
// cancelled wraps errMergeCheckInterrupted.
func (p *Pipeline) mergeCheck(ctx context.Context, t store.Task, br store.Branch, startSHA string, n int) (reopened bool, reason string, err error) {
	reopened, reason, err = p.mergeCheckSlot(ctx, t, br, startSHA, n)
	if err != nil && !reopened && ctx.Err() != nil {
		err = fmt.Errorf("%w: %w", errMergeCheckInterrupted, err)
	}
	return reopened, reason, err
}

// mergeCheckSlot is mergeCheck without the interrupt classification.
func (p *Pipeline) mergeCheckSlot(ctx context.Context, t store.Task, br store.Branch, startSHA string, n int) (reopened bool, reason string, err error) {
	if strings.TrimSpace(p.Cfg.MergeCheckCmd) == "" && !p.Cfg.MergeCheckTaskChecks {
		return false, "", nil
	}
	sibs, err := p.mergeSiblings(ctx, t, startSHA, br.HeadSHA)
	if err != nil || len(sibs) == 0 {
		return false, "", err
	}
	ids := make([]string, len(sibs))
	for i, s := range sibs {
		ids[i] = s.id
	}
	p.logf("%s a%d merge check with %s: %s", t.ID, n, strings.Join(ids, ", "), strings.Join(p.mergeCheckCmds(t, sibs), " && "))

	// The slot covers everything below: the merges, every run and the reopening.
	// The slot covers everything below: the merges, every run and the reopening.
	var acquired bool
	err = gate.WithSlot(ctx, p.GateSlot(store.GateHolder{TaskID: t.ID, Attempt: n}, func() {
		p.logf("%s a%d merge check waiting for a free gate slot (max_parallel_gates = %d)", t.ID, n, p.maxParallelGates())
	}), p.gateLoad(func(load, maxLoad float64) {
		p.logf("%s a%d merge check waiting for load (%.2f > gate_max_load %g)", t.ID, n, load, maxLoad)
	}), func(ctx context.Context) error {
		acquired = true
		reopened, reason, err = p.mergeCheckInSlot(ctx, t, br.HeadSHA, n, sibs)
		return err
	})
	if !acquired {
		return false, "", fmt.Errorf("merge check of %s: wait for a gate slot: %w", t.ID, err)
	}
	return reopened, reason, err
}

// mergeCheckInSlot is the part of mergeCheck that runs while it holds its gate slot.
func (p *Pipeline) mergeCheckInSlot(ctx context.Context, t store.Task, head string, n int, sibs []mergeSibling) (reopened bool, reason string, err error) {
	clashes, err := p.mergeCheckRun(ctx, t, head, n, sibs)
	if err != nil {
		return false, "", err
	}
	if len(clashes) == 0 {
		p.logf("%s a%d merge check ok", t.ID, n)
		return false, "", nil
	}

	var findings []prompt.Finding
	var names []string
	seen := map[string]bool{}
	// The event names the first failing command; with only conflicts, merge_check_cmd.
	cmd := strings.TrimSpace(p.Cfg.MergeCheckCmd)
	for _, c := range clashes {
		if c.cmd != nil {
			cmd = c.cmd.Cmd
			break
		}
	}
	for _, c := range clashes {
		findings = append(findings, mergeClashFinding(c))
		for _, id := range c.siblings {
			if !seen[id] {
				seen[id] = true
				names = append(names, id)
			}
		}
	}
	reason = fmt.Sprintf("merge check failed against sibling task(s) %s", strings.Join(names, ", "))
	p.logf("%s a%d merge check FAIL: clashes with %s", t.ID, n, strings.Join(names, ", "))
	if _, err := p.Store.AppendEvent(ctx, MergeCheckFailedEvent, "", t.ID, map[string]any{
		"attempt": n, "head": head, "cmd": cmd, "siblings": names, "findings": findings,
	}); err != nil {
		return false, "", fmt.Errorf("record the failed merge check of %s; check the mill database and run the task again: %w", t.ID, err)
	}
	// The conflicting files join the task's scope, so that its next attempt may change them.
	if files := mergeConflictFiles(clashes); len(files) > 0 {
		if err := p.Store.AddTaskScopeFiles(ctx, t.ID, "merge-check", files); err != nil {
			return false, "", fmt.Errorf("record the conflicting files %s in the scope of %s after its merge check failed; check the mill database and run the task again: %w", strings.Join(files, ", "), t.ID, err)
		}
	}
	if err := p.requestChanges(ctx, t.ID, n, findings, reason); err != nil {
		return false, "", fmt.Errorf("send %s back to pending after its merge check failed; run `mill review changes %s` by hand: %w", t.ID, t.ID, err)
	}
	return true, reason, nil
}

// mergeCheckRun merges head with every sibling in a throwaway worktree, which it always
// removes, and runs the merge check commands there. It returns no clashes when that passes. Otherwise it merges head
// with one sibling at a time to find the clashing ones; when none clashes alone, the clash is
// reported against all of them.
func (p *Pipeline) mergeCheckRun(ctx context.Context, t store.Task, head string, n int, sibs []mergeSibling) (clashes []mergeClash, err error) {
	parent := filepath.Join(p.Cfg.Worktrees(p.Paths.Root, p.Home), ".merge-check")
	wt, err := integrate.Add(ctx, p.Paths.Root, parent, strings.ReplaceAll(t.ID, "/", "-")+"-", head, nil)
	if err != nil {
		return nil, fmt.Errorf("merge check of %s: %w", t.ID, err)
	}
	defer func() {
		if rerr := wt.Remove(ctx); rerr != nil {
			err = errors.Join(err, fmt.Errorf("removing the merge check worktree %s failed; remove it by hand (git worktree remove --force %s): %w", wt.Dir(), wt.Dir(), rerr))
		}
	}()
	logDir := filepath.Join(p.Paths.Runs, t.ID, fmt.Sprintf("a%d", n), "merge-check")

	found, err := integrate.Isolate(ctx, len(sibs), func(ctx context.Context, idx []int) (*mergeClash, bool, error) {
		picked := make([]mergeSibling, len(idx))
		ids := make([]string, len(idx))
		for i, k := range idx {
			picked[i] = sibs[k]
			ids[i] = sibs[k].id
		}
		c, err := p.mergeAndCheck(ctx, t, wt, head, n, logDir, picked, ids)
		return c, c != nil, err
	})
	if err != nil || !found.Red {
		return nil, err
	}
	if found.Together {
		// No sibling clashes alone: the clash needs several of them, and all are reported.
		return []mergeClash{*found.All}, nil
	}
	for _, c := range found.Clashes {
		clashes = append(clashes, *c.Result)
	}
	return clashes, nil
}

// mergeCheckCmds is what the merge check runs on t merged with sibs: merge_check_cmd, then, with
// merge_check_task_checks, the checks of t and of each sibling, deduplicated by their trimmed
// text in first-seen order, without empty ones.
func (p *Pipeline) mergeCheckCmds(t store.Task, sibs []mergeSibling) []string {
	var cmds []string
	seen := map[string]bool{}
	add := func(c string) {
		c = strings.TrimSpace(c)
		if c != "" && !seen[c] {
			seen[c] = true
			cmds = append(cmds, c)
		}
	}
	add(p.Cfg.MergeCheckCmd)
	if p.Cfg.MergeCheckTaskChecks {
		for _, c := range t.Checks {
			add(c)
		}
		for _, s := range sibs {
			for _, c := range s.checks {
				add(c)
			}
		}
	}
	return cmds
}

// mergeAndCheck is the merge check's probe: it resets wt to head, merges the siblings'
// branches and runs the merge check commands. It returns nil when everything merged and the
// commands passed, and the clash (named after ids) otherwise. With no command to run, the
// merge alone is the check.
func (p *Pipeline) mergeAndCheck(ctx context.Context, t store.Task, wt *integrate.Worktree, head string, n int, logDir string, sibs []mergeSibling, ids []string) (*mergeClash, error) {
	if err := wt.Reset(ctx, head, integrate.CleanUntracked); err != nil {
		return nil, fmt.Errorf("merge check of %s: %w", t.ID, err)
	}
	branches := make([]integrate.Branch, len(sibs))
	for i, s := range sibs {
		branches[i] = integrate.Branch{Ref: s.branch, Message: fmt.Sprintf("mill: merge check of %s with %s", t.ID, s.id)}
	}
	conflict, err := wt.MergeAll(ctx, branches)
	if err != nil {
		return nil, mergeError(t.ID, wt.Dir(), sibs, err)
	}
	if conflict != nil {
		return &mergeClash{siblings: ids, files: conflict.Files}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("merge check of %s interrupted: %w", t.ID, err)
	}
	cmds := p.mergeCheckCmds(t, sibs)
	if len(cmds) == 0 {
		return nil, nil
	}
	co, err := integrate.Run(ctx, gate.Request{
		Options: gate.Options{
			Host: p.Host, Fallback: host.NewExec(), Dir: wt.Dir(), Cmds: cmds, LogDir: logDir,
			Env: p.env(nil), ExtraEnv: p.Cfg.GateEnv, SpareProcesses: p.Cfg.SpareProcessRegexps(), Timeout: p.Cfg.GateTimeout.Duration, Nice: p.Cfg.GateNice,
			Label:     fmt.Sprintf("%s a%d merge check", t.ID, n),
			ReapGrace: p.ReapGrace, ReapPoll: p.ReapPoll,
			TestReports: p.Cfg.TestReports, Probe: p.loadProbe(),
		},
		Now:       p.now,
		Leftovers: mergeLeftovers{p: p, taskID: t.ID},
	}, false, p.Cfg.Rerun)
	if err != nil {
		return nil, fmt.Errorf("merge check of %s: run %s in %s: %w", t.ID, strings.Join(cmds, " && "), wt.Dir(), err)
	}
	g := co.Result
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("merge check of %s interrupted: %w", t.ID, err)
	}
	if g.Passed {
		return nil, nil
	}
	for _, c := range g.Commands {
		if !c.Passed() {
			return &mergeClash{siblings: ids, cmd: &c}, nil
		}
	}
	if len(g.Commands) > 0 {
		c := g.Commands[0]
		return &mergeClash{siblings: ids, cmd: &c}, nil
	}
	// No command ran: the check cannot decide, so it fails, blaming the first command.
	return &mergeClash{siblings: ids, cmd: &gate.CmdResult{Cmd: cmds[0], Exit: -1, Error: g.Reason}}, nil
}

// mergeError describes a failed merge (not a conflict) of MergeAll, naming the sibling task
// whose branch failed to merge. integrate names only the branch ("merge <ref> in <dir>: ...").
func mergeError(taskID, wt string, sibs []mergeSibling, err error) error {
	cause := errors.Unwrap(err)
	for _, s := range sibs {
		if cause != nil && strings.HasPrefix(err.Error(), "merge "+s.branch+" in "+wt+": ") {
			return fmt.Errorf("merge check of %s: merge %s (task %s) in %s: %w", taskID, s.branch, s.id, wt, cause)
		}
	}
	return fmt.Errorf("merge check of %s: %w", taskID, err)
}

// mergeConflictFiles is the sorted, deduplicated set of files that the clashes found as merge
// conflicts (not failed commands).
func mergeConflictFiles(clashes []mergeClash) []string {
	seen := map[string]bool{}
	var files []string
	for _, c := range clashes {
		if c.cmd != nil {
			continue
		}
		for _, f := range c.files {
			if !seen[f] {
				seen[f] = true
				files = append(files, f)
			}
		}
	}
	sort.Strings(files)
	return files
}

// mergeClashFinding describes a clash for the task's next attempt.
func mergeClashFinding(c mergeClash) prompt.Finding {
	with := "verified sibling task " + c.siblings[0]
	if len(c.siblings) > 1 {
		with = "verified sibling tasks " + strings.Join(c.siblings, ", ") + " (together; no single one clashes alone)"
	}
	if c.cmd == nil {
		return prompt.Finding{Source: "merge-check", File: strings.Join(c.files, ", "), Issue: fmt.Sprintf(
			"merging this task with %s conflicts in %s. Change this task so that it merges cleanly with %s, keeping both changes.",
			with, strings.Join(c.files, ", "), strings.Join(c.siblings, ", "))}
	}
	what := fmt.Sprintf("exit %d", c.cmd.Exit)
	if c.cmd.Error != "" {
		what = c.cmd.Error
	}
	issue := fmt.Sprintf("merged with %s, the merge check `%s` fails (%s). Change this task so that it works together with %s.",
		with, c.cmd.Cmd, what, strings.Join(c.siblings, ", "))
	if c.cmd.Tail != "" {
		issue += " Output (last lines):\n" + indent(c.cmd.Tail)
	}
	return prompt.Finding{Source: "merge-check", Issue: issue}
}

// mergeSiblings lists the other tasks of t's goal that are verified (or published) and not
// landed, with a branch, and whose changed files share a directory with t's changes between
// startSHA and head. A sibling whose branch head is already an ancestor of head (such as a
// dependency) adds nothing to the merge and is left out, and so is every task that depends on t,
// directly or not: its branch holds an older head of t and would conflict with t's own code.
// None for a standalone task.
func (p *Pipeline) mergeSiblings(ctx context.Context, t store.Task, startSHA, head string) ([]mergeSibling, error) {
	goal, _ := store.SplitTaskID(t.ID)
	if goal == "" {
		return nil, nil
	}
	files, err := gitx.ChangedPaths(ctx, p.Paths.Root, startSHA, head)
	if err != nil {
		return nil, fmt.Errorf("merge check of %s: list its changed files: %w", t.ID, err)
	}
	dirs := fileDirs(files)
	if len(dirs) == 0 {
		return nil, nil
	}
	tasks, err := p.Store.GoalTasks(ctx, goal)
	if err != nil {
		return nil, fmt.Errorf("merge check of %s: list the tasks of goal %s: %w", t.ID, goal, err)
	}
	desc, err := p.Store.TaskDescendants(ctx, t.ID)
	if err != nil {
		return nil, fmt.Errorf("merge check of %s: list the tasks that depend on it: %w", t.ID, err)
	}
	dependents := make(map[string]bool, len(desc))
	for _, id := range desc {
		dependents[id] = true
	}
	var out []mergeSibling
	for _, s := range tasks {
		if s.ID == t.ID || dependents[s.ID] || (s.Status != store.TaskVerified && !store.IsPublished(s.Status)) {
			continue
		}
		sb, err := p.Store.GetBranch(ctx, s.ID)
		if err != nil {
			return nil, fmt.Errorf("merge check of %s: read the branch of verified sibling %s: %w", t.ID, s.ID, err)
		}
		from := sb.StartSHA
		if from == "" {
			from = sb.BaseSHA
		}
		sfiles, err := gitx.ChangedPaths(ctx, p.Paths.Root, from, sb.HeadSHA)
		if err != nil {
			return nil, fmt.Errorf("merge check of %s: list the changed files of sibling %s: %w", t.ID, s.ID, err)
		}
		shares := false
		for d := range fileDirs(sfiles) {
			if dirs[d] {
				shares = true
				break
			}
		}
		if !shares {
			continue
		}
		// The branch, not the recorded head: it is what the check would merge.
		contained, err := gitx.IsAncestor(ctx, p.Paths.Root, "refs/heads/"+sb.Name, head)
		if err != nil {
			return nil, fmt.Errorf("merge check of %s: cannot tell whether %s already contains sibling %s; check that branch %s exists, then run the task again: %w", t.ID, strx.ShortN(head, 10), s.ID, sb.Name, err)
		}
		if !contained {
			out = append(out, mergeSibling{id: s.ID, branch: sb.Name, checks: s.Checks})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].id < out[j].id })
	return out, nil
}

// fileDirs is the set of directories holding files ("." for the repository root).
func fileDirs(files []string) map[string]bool {
	dirs := map[string]bool{}
	for _, f := range files {
		dirs[path.Dir(f)] = true
	}
	return dirs
}
