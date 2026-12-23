package doctor

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// checkUncovered warns once for each goal of the repository with unfinished work
// (needs.Unfinished) that no live `mill run` covers, naming the run that does. The run lock at
// lockPath is probed, never taken. When no goal is uncovered it reports one OK check; when the
// store or the lock cannot be read it warns that it could not decide.
func checkUncovered(ctx context.Context, storePath string, repo store.Repo, lockPath string) []Check {
	undecided := func(err error) []Check {
		return []Check{{Name: "uncovered", Status: Warn,
			Detail: fmt.Sprintf("could not decide whether a live mill run covers every goal with unfinished work: %v; run mill needs to see what waits", err)}}
	}
	_, sc, held, err := runlock.Holder(lockPath)
	if err != nil {
		return undecided(fmt.Errorf("%w; check who holds %s", err, lockPath))
	}
	s, err := store.Open(ctx, storePath, store.Options{Repo: repo})
	if err != nil {
		return undecided(err)
	}
	defer s.Close()
	goals, err := s.ListGoals(ctx)
	if err != nil {
		return undecided(fmt.Errorf("list goals: %w", err))
	}
	var out []Check
	for _, g := range goals {
		if held && sc.Covers(g.ID) {
			continue
		}
		tasks, err := s.GoalTasks(ctx, g.ID)
		if err != nil {
			return undecided(fmt.Errorf("list the tasks of %s: %w", g.ID, err))
		}
		unfinished, err := needs.Unfinished(ctx, s, g, tasks)
		if err != nil {
			return undecided(err)
		}
		if !unfinished {
			continue
		}
		cmd, err := needs.UncoveredCommand(ctx, s, g, tasks)
		if err != nil {
			return undecided(err)
		}
		out = append(out, Check{Name: "uncovered", Status: Warn,
			Detail: fmt.Sprintf("goal %s has unfinished work and no live mill run covers it: nothing carries it on; run %s", g.ID, cmd)})
	}
	if len(out) == 0 {
		return []Check{{Name: "uncovered", Status: OK, Detail: "every goal with unfinished work has a live mill run"}}
	}
	return out
}
