package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/fanin"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

// FanInResolveError is why FanInResolver's resolver did not resolve a stop.
type FanInResolveError struct {
	msg string
	// BudgetRef is the task or goal whose budget does not cover the resolver, when that is why.
	BudgetRef string
}

func (e *FanInResolveError) Error() string { return e.msg }

// FanInResolver returns the fanin.Resolver of task t whose worktree is wt: for each stop it
// runs the resolver agent once on the stop's files, recording the attempt with origin, and
// checks that no conflict markers are left. It returns a *FanInResolveError naming the stop's step and
// files when the resolver fails, stops, or leaves markers. baseCommits are the commits the
// task is restacked onto, shown to the resolver.
func (p *Pipeline) FanInResolver(t store.Task, wt string, baseCommits []prompt.BaseCommit, origin string) fanin.Resolver {
	return func(ctx context.Context, stop fanin.Stop) error {
		ctx = WithAttemptOrigin(ctx, origin)
		if why, ref := p.restackDepsResolve(ctx, t, wt, stop, baseCommits); why != "" {
			return &FanInResolveError{BudgetRef: ref,
				msg: fmt.Sprintf("%s conflicts in %s and the resolver could not resolve them: %s", stop.Step, strings.Join(stop.Files, ", "), why)}
		}
		return nil
	}
}
