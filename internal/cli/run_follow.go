package cli

import (
	"context"
	"errors"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskmove"
)

// runFollowTask is the scheduler's FollowTask of a run: a verified task whose dependency got a
// new head is moved onto it with the resolver (taskmove.Move), then gated and verified there by
// the pipeline's follow entry; the implementer runs only when the move, the gate or the
// verifier fails.
func runFollowTask(p *pipeline.Pipeline, s *store.Store, cfg config.Config, paths project.Paths, live func() config.Config, who string) func(context.Context, string) (pipeline.Outcome, error) {
	move := func(ctx context.Context, t store.Task) (pipeline.FollowMoved, error) {
		c := cfg
		if live != nil {
			c = live()
		}
		rv := &taskmove.Resolver{Pipeline: p, Out: p.Out, Who: who}
		mr, err := taskmove.Move(ctx, s, c, paths, t, rv)
		var be *taskmove.BlockedError
		if errors.As(err, &be) {
			return pipeline.FollowMoved{Failed: be.Reason}, nil
		}
		if err != nil {
			return pipeline.FollowMoved{}, err
		}
		return pipeline.FollowMoved{OntoSHA: mr.OntoSHA, OldStart: mr.OldStart, NewStart: mr.NewStart,
			OldHead: mr.OldHead, NewHead: mr.NewHead, UpToDate: mr.UpToDate, Resolved: mr.Resolved}, nil
	}
	return func(ctx context.Context, id string) (pipeline.Outcome, error) {
		return p.Follow(ctx, id, move)
	}
}
