package cli

import (
	"context"
	"fmt"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

func runTaskRepublish(ctx context.Context, env Env, args []string) int {
	fs := newFlags(env, "task republish")
	id, code, ok := goalArg(env, "task republish", "mill task republish <id>", fs, args)
	if !ok {
		return code
	}
	fail := func(err error) int {
		fmt.Fprintf(env.Stderr, "mill task republish: %v\n", err)
		return ExitError
	}
	paths, cfg, s, err := openProject(ctx, env)
	if err != nil {
		return fail(err)
	}
	defer s.Close()

	release, err := claimTasksAs(ctx, env, s, store.NewClaimer("task republish"), id)
	if err != nil {
		return fail(err)
	}
	defer release()

	t, err := s.GetTask(ctx, id)
	if err != nil {
		return fail(err)
	}
	if !store.IsPublished(t.Status) {
		return fail(fmt.Errorf("task %s is %s: only a published, ci-green, ci-red or mergeable task can be pushed again; publish it first with `mill review approve %s`", id, t.Status, id))
	}
	res, err := publish.Publish(ctx, publish.Options{Store: s, Cfg: cfg, Paths: paths, TaskID: id, Out: env.Stdout, Renew: true, GateSlotPoll: approveGateSlotPoll})
	if err != nil {
		return fail(fmt.Errorf("pushing %s again failed: %w; nothing was pushed, fix the cause and run `mill task republish %s` again", id, err, id))
	}
	fmt.Fprintf(env.Stdout, "%s: pushed again at %s on %s/%s; CI starts on the new commit\n", id, strx.ShortN(res.SHA, 10), res.Remote, res.Ref)
	publish.PrintHookReport(env.Stdout, env.Stderr, res)
	return ExitOK
}
