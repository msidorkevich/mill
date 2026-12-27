package cli

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/overlap"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// combinedHoldBack runs the combined check over the verified (not yet published) tasks among
// ids, the goal's tasks in review order, before review approve --goal publishes any of them.
// While the check is red it sets aside the pair it reports (or the culprit alone) and checks
// the rest again, until it is green or fewer than two tasks remain. A task that conflicts with
// the base branch is not checked, because its approval moves it onto the base first; it is set
// aside only when it conflicts with a sibling too (leaveOutBaseConflicts). It returns the tasks set
// aside, after printing why for each pair. Combined releases its claims before it returns,
// so the caller holds none of them when it takes its publish claims. An error means the check
// could not decide; nothing should be published then.
func combinedHoldBack(ctx context.Context, env Env, paths project.Paths, cfg config.Config, s *store.Store, goalID string, ids []string) (held []string, err error) {
	tasks, err := s.GoalTasks(ctx, goalID)
	if err != nil {
		return nil, err
	}
	verified := map[string]bool{}
	for _, t := range tasks {
		verified[t.ID] = t.Status == store.TaskVerified
	}
	var set []string
	for _, id := range ids {
		if verified[id] {
			set = append(set, id)
		}
	}
	if len(set) == 0 {
		return nil, nil
	}
	others, err := overlappingOtherGoals(ctx, paths, s, goalID, set)
	if err != nil {
		return nil, fmt.Errorf("combined check: %w; nothing was published (skip the check with --no-combined)", err)
	}
	if len(set)+len(others) < 2 {
		return nil, nil
	}
	skip := "; nothing was published (skip the check with --no-combined)"
	if err := gitx.Fetch(ctx, paths.Root, cfg.Remote); err != nil {
		return nil, fmt.Errorf("combined check: fetch %s: %w%s", cfg.Remote, err, skip)
	}
	if set, held, err = leaveOutBaseConflicts(ctx, env, paths, cfg, s, set); err != nil {
		return nil, fmt.Errorf("combined check: %w%s", err, skip)
	}
	if len(set) == 0 || len(set)+len(others) < 2 {
		return held, nil
	}
	out := &lockedWriter{w: env.Stdout}
	p, err := newPipeline(env, "review approve", paths, cfg, "", s, out)
	if err != nil {
		return nil, fmt.Errorf("combined check: %w%s", err, skip)
	}
	p.MaxParallelGates = cfg.MaxParallelGates
	claimer := store.NewClaimer("review approve")
	for len(set) > 0 && len(set)+len(others) >= 2 {
		res, err := keeper.Combined(ctx, keeper.Options{
			Store: s, Cfg: cfg, Paths: paths, Host: p.Host, Pipeline: p, Goal: "", Tasks: slices.Concat(set, others),
			Out: out, Claimer: claimer, MaxParallelGates: cfg.MaxParallelGates, GateSlotPoll: approveGateSlotPoll, Sleep: env.FetchSleep,
		})
		if err != nil {
			return nil, fmt.Errorf("%w%s", err, skip)
		}
		if !res.Ran || res.Passed {
			return held, nil
		}
		pair := []string{res.Culprit}
		if res.Partner != "" {
			pair = append(pair, res.Partner)
		}
		if res.Culprit == "" || slices.ContainsFunc(pair, func(id string) bool { return !slices.Contains(set, id) && !slices.Contains(others, id) }) {
			return nil, fmt.Errorf("combined check over %s is red but names no culprit among them (culprit %q, partner %q): %s%s",
				strings.Join(slices.Concat(set, others), ", "), res.Culprit, res.Partner, strings.TrimSpace(res.Failed), skip)
		}
		failed := strings.TrimSpace(res.Failed)
		var own, foreign []string
		for _, id := range pair {
			if slices.Contains(others, id) {
				foreign = append(foreign, id)
			} else {
				own = append(own, id)
			}
		}
		if len(foreign) > 0 {
			// A task of another goal is never published here; only the goal's own task is held.
			others = slices.DeleteFunc(others, func(id string) bool { return slices.Contains(foreign, id) })
			if len(own) == 0 {
				fmt.Fprintf(env.Stderr, "combined check: %s of another goal fails or conflicts: %s; leaving it out of the check\n",
					strings.Join(foreign, ", "), failed)
				continue
			}
			fmt.Fprintf(env.Stderr, "combined check: %s conflicts with %s of goal %s: %s; not publishing %s. Fix one and run `mill review approve` again\n",
				strings.Join(own, ", "), strings.Join(foreign, ", "), goalOf(foreign[0]), failed, strings.Join(own, ", "))
			held = append(held, own...)
			set = slices.DeleteFunc(set, func(id string) bool { return slices.Contains(own, id) })
			continue
		}
		if res.Partner != "" {
			fmt.Fprintf(env.Stderr, "combined check: %s conflicts with %s: %s; not publishing them. Fix one and run `mill review approve` again\n",
				res.Culprit, res.Partner, failed)
		} else {
			fmt.Fprintf(env.Stderr, "combined check: %s fails: %s; not publishing it. Fix it and run `mill review approve` again\n",
				res.Culprit, failed)
		}
		held = append(held, pair...)
		set = slices.DeleteFunc(set, func(id string) bool { return slices.Contains(pair, id) })
	}
	return held, nil
}

// goalOf returns the goal part of a task ID such as "g1/a".
func goalOf(taskID string) string {
	g, _, _ := strings.Cut(taskID, "/")
	return g
}

// overlappingOtherGoals returns the ready branches of other open goals that share changed paths
// (overlap.Shared) with a task of set: tasks verified with a passed gate on their head, or
// published. They join the combined check but are never published by approve.
func overlappingOtherGoals(ctx context.Context, paths project.Paths, s *store.Store, goalID string, set []string) ([]string, error) {
	changed := func(br store.Branch) ([]string, error) {
		start := br.StartSHA
		if start == "" {
			start = br.BaseSHA
		}
		if start == "" {
			return nil, fmt.Errorf("branch %s has no recorded starting point; rebase it with `mill task rebase`", br.Name)
		}
		return overlap.Paths(ctx, paths.Root, start, br.HeadSHA)
	}
	var mine [][]string
	for _, id := range set {
		br, err := s.GetBranch(ctx, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, fmt.Errorf("read the branch of %s: %w", id, err)
		}
		if br.HeadSHA == "" {
			continue
		}
		ps, err := changed(br)
		if err != nil {
			return nil, fmt.Errorf("changed paths of %s: %w", id, err)
		}
		mine = append(mine, ps)
	}
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return nil, err
	}
	var others []string
	for _, g := range goals {
		if g.ID == goalID || g.Status == store.GoalLanded {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return nil, err
		}
		for _, t := range tasks {
			if t.Status != store.TaskVerified && !store.IsPublished(t.Status) {
				continue
			}
			br, err := s.GetBranch(ctx, t.ID)
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			if err != nil {
				return nil, fmt.Errorf("read the branch of %s: %w", t.ID, err)
			}
			if br.Name == "" || br.HeadSHA == "" || br.GateSHA != br.HeadSHA {
				continue
			}
			ps, err := changed(br)
			if err != nil {
				return nil, fmt.Errorf("changed paths of %s: %w", t.ID, err)
			}
			if slices.ContainsFunc(mine, func(m []string) bool { return len(overlap.Shared(m, ps)) > 0 }) {
				others = append(others, t.ID)
			}
		}
	}
	return others, nil
}

// leaveOutBaseConflicts splits set, verified tasks in review order, for the combined check, which
// merges every branch onto the remote base branch. A task whose branch conflicts with that base
// would always make it red, so it is left out and goes on to its approval, which resolves the
// conflict. When its own change also conflicts with that of a task of set that neither depends on it
// nor is one of its dependencies, both are held back and the pair is printed, as for a pair the
// check finds; base commits that only one of the two branches contains do not count. It returns the tasks left to check and those held back.
func leaveOutBaseConflicts(ctx context.Context, env Env, paths project.Paths, cfg config.Config, s *store.Store, set []string) (check, held []string, err error) {
	upstream := cfg.Remote + "/" + cfg.BaseBranch
	base, err := gitx.RevParse(ctx, paths.Root, "refs/remotes/"+upstream)
	if err != nil {
		return nil, nil, fmt.Errorf("remote %s has no branch %s: %w", cfg.Remote, cfg.BaseBranch, err)
	}
	own, files := map[string]gitx.Change{}, map[string][]string{}
	for _, id := range set {
		br, err := s.GetBranch(ctx, id)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return nil, nil, fmt.Errorf("read the branch of %s: %w", id, err)
		}
		if br.HeadSHA == "" {
			continue // the publish reports it
		}
		start := br.StartSHA
		if start == "" {
			start = br.BaseSHA
		}
		own[id] = gitx.Change{Start: start, Head: br.HeadSHA}
		if files[id], err = gitx.MergeConflicts(ctx, paths.Root, base, br.HeadSHA); err != nil {
			return nil, nil, fmt.Errorf("conflict check of %s against %s: %w", id, upstream, err)
		}
	}
	for i, id := range set {
		for _, other := range set[:i] {
			if len(files[id]) == 0 && len(files[other]) == 0 || own[id].Head == "" || own[other].Head == "" ||
				slices.Contains(held, id) || slices.Contains(held, other) {
				continue
			}
			related, err := dependsOn(ctx, s, id, other) // set lists dependencies first
			if err != nil {
				return nil, nil, err
			}
			if related {
				continue
			}
			for _, t := range []string{other, id} {
				if own[t].Start == "" {
					return nil, nil, fmt.Errorf("task %s has no recorded starting point, so its own change cannot be told apart; rebase it with `mill task rebase %s`", t, t)
				}
			}
			clash, err := gitx.ChangesConflict(ctx, paths.Root, own[other], own[id])
			if err != nil {
				return nil, nil, fmt.Errorf("conflict check of %s against %s: %w", id, other, err)
			}
			if len(clash) > 0 {
				fmt.Fprintf(env.Stderr, "combined check: %s conflicts with %s: merge conflict in %s; not publishing them. Fix one and run `mill review approve` again\n",
					id, other, strings.Join(clash, ", "))
				held = append(held, id, other)
			}
		}
	}
	for _, id := range set {
		switch {
		case slices.Contains(held, id):
		case len(files[id]) > 0:
			fmt.Fprintf(env.Stdout, "combined check: %s conflicts with %s in %s; left out, its approval resolves the conflict\n",
				id, upstream, strings.Join(files[id], ", "))
		default:
			check = append(check, id)
		}
	}
	return check, held, nil
}

// dependsOn reports whether task id depends on dep, directly or through other tasks.
func dependsOn(ctx context.Context, s *store.Store, id, dep string) (bool, error) {
	seen := map[string]bool{id: true}
	for queue := []string{id}; len(queue) > 0; queue = queue[1:] {
		deps, err := s.TaskDeps(ctx, queue[0])
		if err != nil {
			return false, fmt.Errorf("read the dependencies of %s: %w", queue[0], err)
		}
		for _, d := range deps {
			if d == dep {
				return true, nil
			}
			if !seen[d] {
				seen[d] = true
				queue = append(queue, d)
			}
		}
	}
	return false, nil
}
