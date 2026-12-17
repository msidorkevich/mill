package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskmove"
)

// retryBaseCheck brings a blocked task up to date with the base branch before `mill run` retries
// it. Its check is scheduler.Options.BaseCheck, for a task blocked by its gate failing on its
// starting point: it also runs the commands that failed there again on the new starting point.
// Its bringUpToDate is scheduler.Options.BringUpToDate, for a task blocked by a flaky gate.
type retryBaseCheck struct {
	env     Env
	s       *store.Store
	cfg     config.Config
	paths   project.Paths
	p       *pipeline.Pipeline
	claimer store.Claimer
	out     io.Writer
	// landParent lands a dependency the forge reports merged (syncer.LandParent).
	landParent func(ctx context.Context, parentID string) (bool, error)
}

// check brings t up to date with the base branch and runs the gate commands that failed on t's
// starting point again on its new one. It returns "" when they pass and otherwise the reason t
// stays blocked.
func (c retryBaseCheck) check(ctx context.Context, t store.Task) (string, error) {
	return c.move(ctx, t, c.gate)
}

// bringUpToDate brings t up to date with the base branch, running no gate on its starting
// point. It returns "" or the reason t stays blocked.
func (c retryBaseCheck) bringUpToDate(ctx context.Context, t store.Task) (string, error) {
	return c.move(ctx, t, nil)
}

// move lands the dependencies of t the forge reports merged, restacks the unlanded ones onto
// the current base branch (parents first) and moves t onto them or onto the base branch. Then,
// with t still claimed, it calls then, if not nil. It returns "" or the reason t stays blocked.
func (c retryBaseCheck) move(ctx context.Context, t store.Task, then func(context.Context, store.Task) (string, error)) (reason string, err error) {
	ancestors, err := retryBaseAncestors(ctx, c.s, t.ID)
	if err != nil {
		return "", fmt.Errorf("list the dependencies of %s: %w", t.ID, err)
	}
	if err := c.landMerged(ctx, ancestors); err != nil {
		return "", err
	}

	// Hold t and its unlanded dependencies while they move.
	held := []string{t.ID}
	for _, id := range ancestors {
		dt, err := c.s.GetTask(ctx, id)
		if err != nil {
			return "", err
		}
		if dt.Status != store.TaskLanded {
			held = append(held, id)
		}
	}
	if err := c.s.ClaimTasks(ctx, c.claimer, held); err != nil {
		return "", fmt.Errorf("claim %s to bring them up to date with %s: %w; run `mill run %s --retry-blocked` again once they are free",
			strings.Join(held, ", "), c.cfg.BaseBranch, err, retryBaseGoalArg(t))
	}
	defer func() {
		if rerr := c.s.ReleaseClaims(context.WithoutCancel(ctx), c.claimer, held); rerr != nil {
			err = errors.Join(err, fmt.Errorf("release the claims on %s: %w", strings.Join(held, ", "), rerr))
		}
	}()

	rv := &taskmove.Resolver{Pipeline: c.p, Out: c.out, Who: "run"}
	if reason, err := c.restackParents(ctx, t, ancestors, rv); reason != "" || err != nil {
		return reason, err
	}
	now, err := c.s.GetTask(ctx, t.ID)
	if err != nil {
		return "", err
	}
	mr, err := taskmove.Move(ctx, c.s, c.cfg, c.paths, now, rv)
	if err != nil {
		onto := mr.Onto
		if onto == "" {
			onto = "its current base"
		}
		return fmt.Sprintf("moving %s onto %s before the retry failed: %v; fix it, then mill run %s --retry-blocked", t.ID, onto, err, retryBaseGoalArg(t)), nil
	}
	if !mr.UpToDate {
		fmt.Fprintf(c.out, "%s: moved onto %s (%s) before the retry\n", t.ID, mr.Onto, strx.ShortN(mr.OntoSHA, 10))
	}
	if then == nil {
		return "", nil
	}
	return then(ctx, now)
}

// landMerged lands every published dependency in ancestors whose review the forge reports
// merged, as auto-publish does. Without a status hook answering forge queries nothing is
// landed here; `mill sync` lands merges then.
func (c retryBaseCheck) landMerged(ctx context.Context, ancestors []string) error {
	if c.landParent == nil || !hook.ForgeQueries(c.cfg) {
		return nil
	}
	po := publish.Options{Store: c.s, Cfg: c.cfg, Paths: c.paths}
	for _, id := range ancestors {
		dt, err := c.s.GetTask(ctx, id)
		if err != nil {
			return err
		}
		if !store.IsPublished(dt.Status) {
			continue
		}
		db, err := c.s.GetBranch(ctx, id)
		if err != nil {
			return fmt.Errorf("dependency %s is %s but its branch cannot be loaded: %w", id, dt.Status, err)
		}
		if db.PublishedRef == "" {
			continue
		}
		state, err := publish.ForgeReviewState(ctx, po, db.PublishedRef)
		if err != nil {
			return fmt.Errorf("check whether %s (the review of dependency %s) was merged: %w; run `mill sync`, then retry", db.PublishedRef, id, err)
		}
		if state != "merged" {
			continue
		}
		landed, err := c.landParent(ctx, id)
		if err != nil {
			return fmt.Errorf("the forge reports %s merged but landing %s failed: %w", db.PublishedRef, id, err)
		}
		if landed {
			fmt.Fprintf(c.out, "%s: landed (its review %s was merged)\n", id, db.PublishedRef)
		}
	}
	return nil
}

// restackParents moves every unlanded dependency in ancestors (parents first) that does not
// contain the current base tip or its own unlanded dependencies onto them, with reprepareTask,
// which gives each its status back. It returns a reason naming the step and the dependency
// when one cannot be moved.
func (c retryBaseCheck) restackParents(ctx context.Context, t store.Task, ancestors []string, rv *taskmove.Resolver) (string, error) {
	tip := ""
	for _, id := range ancestors {
		dt, err := c.s.GetTask(ctx, id)
		if err != nil {
			return "", err
		}
		if dt.Status == store.TaskLanded {
			continue
		}
		if !store.Done(dt.Status) {
			return fmt.Sprintf("dependency %s of %s is %s, so it cannot be restacked onto %s; run it first, then mill run %s --retry-blocked",
				id, t.ID, dt.Status, c.cfg.BaseBranch, retryBaseGoalArg(t)), nil
		}
		if tip == "" {
			if tip, err = taskmove.CurrentBaseTip(ctx, c.cfg, c.paths.Root); err != nil {
				return "", err
			}
		}
		current, err := retryBaseContains(ctx, c.s, c.paths.Root, id, tip)
		if err != nil {
			return "", fmt.Errorf("check whether dependency %s of %s is on %s: %w", id, t.ID, c.cfg.BaseBranch, err)
		}
		if current {
			continue
		}
		from := dt.Status
		dt.RestackBlockedFrom = from
		if err := reprepareTask(ctx, c.env, c.s, c.cfg, c.paths, rv, dt); err != nil {
			return fmt.Sprintf("restacking dependency %s of %s onto %s failed: %v; fix it, then mill run %s --retry-blocked",
				id, t.ID, c.cfg.BaseBranch, err, retryBaseGoalArg(t)), nil
		}
		now, err := c.s.GetTask(ctx, id)
		if err != nil {
			return "", err
		}
		if !store.Done(now.Status) {
			return fmt.Sprintf("restacking dependency %s of %s onto %s left it %s (%s); fix it, then mill run %s --retry-blocked",
				id, t.ID, c.cfg.BaseBranch, now.Status, now.Reason, retryBaseGoalArg(t)), nil
		}
		fmt.Fprintf(c.out, "%s: restacked onto %s (%s) for the retry of %s; %s again\n", id, c.cfg.BaseBranch, strx.ShortN(tip, 10), t.ID, now.Status)
	}
	return "", nil
}

// gate runs the gate commands that failed on t's starting point again on its new starting
// point, in a temporary detached worktree.
func (c retryBaseCheck) gate(ctx context.Context, t store.Task) (string, error) {
	br, err := c.s.GetBranch(ctx, t.ID)
	if err != nil {
		return "", fmt.Errorf("read the branch of %s: %w", t.ID, err)
	}
	start := br.StartSHA
	if start == "" {
		start = br.BaseSHA
	}
	if start == "" {
		return "", fmt.Errorf("task %s has no recorded starting point to run its gate on", t.ID)
	}
	cmds, err := retryBaseCommands(ctx, c.s, c.cfg, t)
	if err != nil {
		return "", err
	}
	if len(cmds) == 0 {
		fmt.Fprintf(c.out, "%s: none of the gate commands that failed on its starting point is configured any more; retrying it\n", t.ID)
		return "", nil
	}

	parent := filepath.Join(c.cfg.Worktrees(c.paths.Root, c.p.Home), ".base", t.ID)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return "", fmt.Errorf("create the base worktree directory: %w", err)
	}
	dir, err := os.MkdirTemp(parent, "retry-")
	if err != nil {
		return "", fmt.Errorf("create the base worktree directory: %w", err)
	}
	if err := gitx.AddDetachedWorktree(ctx, c.paths.Root, dir, start); err != nil {
		if rmErr := os.RemoveAll(dir); rmErr != nil {
			return "", fmt.Errorf("create a worktree at %s: %w; and removing %s failed: %v", strx.ShortN(start, 10), err, dir, rmErr)
		}
		return "", fmt.Errorf("create a worktree at %s: %w", strx.ShortN(start, 10), err)
	}
	defer func() {
		if rmErr := gitx.RemoveWorktree(context.WithoutCancel(ctx), c.paths.Root, dir); rmErr != nil {
			fmt.Fprintf(c.out, "%s: warning: removing the temporary base worktree failed: %v; run `git worktree remove --force %s`\n", t.ID, rmErr, dir)
		}
	}()
	if err := os.MkdirAll(filepath.Join(c.paths.Runs, t.ID), 0o755); err != nil {
		return "", fmt.Errorf("create the gate log directory: %w", err)
	}
	logDir, err := os.MkdirTemp(filepath.Join(c.paths.Runs, t.ID), "retry-base-")
	if err != nil {
		return "", fmt.Errorf("create the gate log directory: %w", err)
	}
	allow := append(append([]string{}, host.DefaultEnvAllow...), c.cfg.EnvAllow...)
	g := gate.Run(ctx, gate.Options{
		Host: c.p.Host, Fallback: host.NewExec(), Dir: dir, Cmds: cmds, LogDir: logDir,
		Env: host.AllowEnv(os.Environ(), allow), ExtraEnv: c.cfg.GateEnv, SpareProcesses: c.cfg.SpareProcessRegexps(),
		Timeout: c.cfg.GateTimeout.Duration, Nice: c.cfg.GateNice, Label: t.ID + " retry base gate",
		TestReports: c.cfg.TestReports,
	})
	if ctx.Err() != nil {
		return "", fmt.Errorf("the gate on the starting point of %s was interrupted: %w", t.ID, ctx.Err())
	}
	if g.Passed {
		fmt.Fprintf(c.out, "%s: gate passes on %s at %s; retrying it\n", t.ID, c.cfg.BaseBranch, strx.ShortN(start, 10))
		return "", nil
	}
	var failing []string
	for _, cr := range g.Commands {
		if !cr.Passed() {
			failing = append(failing, cr.Cmd)
		}
	}
	if len(failing) == 0 {
		failing = cmds
	}
	return fmt.Sprintf("gate command(s) %s still fail on %s at %s; fix it on %s, then %s",
		retryBaseQuote(failing), c.cfg.BaseBranch, strx.ShortN(start, 10), c.cfg.BaseBranch, retryBaseNext(t)), nil
}

// retryBaseCommands returns the gate commands (check_cmd, then the task's checks) to run on
// t's starting point: those its latest gate-base-failing event names that are still gate
// commands. The task's own checks are expected to fail before it is implemented, so only the
// commands found failing on the base count. An event naming no commands runs them all.
func retryBaseCommands(ctx context.Context, s *store.Store, cfg config.Config, t store.Task) ([]string, error) {
	all := strx.NonEmpty(append([]string{cfg.CheckCmd}, t.Checks...))
	evs, err := s.TaskEvents(ctx, t.ID)
	if err != nil {
		return nil, fmt.Errorf("task %s: read its events: %w", t.ID, err)
	}
	var last *store.Event
	for i := range evs {
		if evs[i].Kind == scheduler.EventGateBaseFailing {
			last = &evs[i]
		}
	}
	if last == nil {
		return all, nil
	}
	var d struct {
		Commands []string `json:"commands"`
	}
	if err := json.Unmarshal(last.Data, &d); err != nil {
		return nil, fmt.Errorf("task %s: corrupt %s event %d: %w; check the mill database", t.ID, last.Kind, last.Seq, err)
	}
	if len(d.Commands) == 0 {
		return all, nil
	}
	var out []string
	for _, c := range all {
		if slices.Contains(d.Commands, c) {
			out = append(out, c)
		}
	}
	return out, nil
}

// retryBaseAncestors returns every task id depends on, directly or not, parents first.
func retryBaseAncestors(ctx context.Context, s *store.Store, id string) ([]string, error) {
	var out []string
	seen := map[string]bool{}
	var visit func(id string) error
	visit = func(id string) error {
		deps, err := s.TaskDeps(ctx, id)
		if err != nil {
			return err
		}
		for _, d := range deps {
			if seen[d] {
				continue
			}
			seen[d] = true
			if err := visit(d); err != nil {
				return err
			}
			out = append(out, d)
		}
		return nil
	}
	return out, visit(id)
}

// retryBaseContains reports whether task id's branch contains the base tip and the branch
// head of each of its unlanded dependencies.
func retryBaseContains(ctx context.Context, s *store.Store, root, id, tip string) (bool, error) {
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		return false, err
	}
	head, err := gitx.RevParse(ctx, root, br.Name)
	if err != nil {
		return false, fmt.Errorf("branch %q: %w", br.Name, err)
	}
	tips := []string{tip}
	deps, err := s.TaskDeps(ctx, id)
	if err != nil {
		return false, err
	}
	for _, d := range deps {
		dt, err := s.GetTask(ctx, d)
		if err != nil {
			return false, err
		}
		if dt.Status == store.TaskLanded {
			continue
		}
		db, err := s.GetBranch(ctx, d)
		if err != nil {
			return false, fmt.Errorf("dependency %s: %w", d, err)
		}
		dh, err := gitx.RevParse(ctx, root, db.Name)
		if err != nil {
			return false, fmt.Errorf("branch %q: %w", db.Name, err)
		}
		tips = append(tips, dh)
	}
	for _, sha := range tips {
		ok, err := gitx.IsAncestor(ctx, root, sha, head)
		if err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

// retryBaseNext is the command that retries t.
func retryBaseNext(t store.Task) string {
	if t.GoalID == "" {
		return "mill task run --file <file> --retry"
	}
	return fmt.Sprintf("mill run %s --retry-blocked", t.GoalID)
}

// retryBaseGoalArg is the goal to name in `mill run <goal> --retry-blocked` for t.
func retryBaseGoalArg(t store.Task) string {
	if t.GoalID == "" {
		return t.ID
	}
	return t.GoalID
}

func retryBaseQuote(cmds []string) string {
	q := make([]string, len(cmds))
	for i, c := range cmds {
		q[i] = "`" + c + "`"
	}
	return strings.Join(q, ", ")
}
