package keeper

import (
	"context"

	"github.com/msidorkevich/mill/internal/store"
)

// CIPass runs only the CI part of Pass: the CI status query (cistatus.Poll) and its failure
// report, the CI results recorded earlier, the ready event for green PRs whose dependencies
// landed (readyForReview) and the CI fixer of red PRs (fixCI). It runs no sync, restack, gate,
// publish or combined check, so it can run between passes, while a Pass or a combined check
// runs in the same process.
//
// The CI fixer is always queued as keeper work (QueueWork is forced on): RunWork runs it. A
// green task whose published tree differs from its head is left to the next Pass, which
// re-publishes it.
//
// CIPass claims each task it changes with a claimer of its own, never the caller's, so it never
// shares the claim of a Pass running with the same claimer: a task claimed by another step (a
// restack, a publish, a fixer) is listed in Result.Busy and left to a later CIPass, not waited
// on. A task is marked ready only at the published commit its green status was read for.
func CIPass(ctx context.Context, o Options) (Result, error) {
	steps := &stepper{fn: o.Step}
	defer steps.finish()
	o.steps = steps
	res := newResult()
	o.Claimer = ciPassClaimer(o.Claimer)
	o.QueueWork = true
	k := &keeper{Options: o, upstream: o.Cfg.Remote + "/" + o.Cfg.BaseBranch, res: &res, recheck: &mergeRecheck{},
		fanInBad: map[string]bool{}, ciOnly: true}
	if err := k.pollCI(ctx); err != nil {
		return res, err
	}
	if err := k.actOnCI(ctx); err != nil {
		return res, err
	}
	return res, nil
}

// ciPassClaimer is a claimer with a new owner for a CIPass started with c: it has c's role,
// command, process and executable, so its claims show and are judged alive like c's, but a
// claim c holds is another owner's to it, so busy.
func ciPassClaimer(c store.Claimer) store.Claimer {
	if c.Owner == "" {
		return store.NewClaimer("keep")
	}
	n := store.NewClaimer(c.Role)
	n.PID, n.Command, n.Executable = c.PID, c.Command, c.Executable
	return n
}
