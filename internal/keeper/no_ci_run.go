package keeper

import (
	"context"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
)

// NoCIRun is a published task whose published sha has had no CI run since its push, past
// ci_start_grace. It is not CI pending: the push most likely started no CI at all.
type NoCIRun struct {
	TaskID string `json:"task_id"`
	// SHA is the published sha that has no CI run.
	SHA string `json:"sha"`
	// PushedAt is when the sha was pushed.
	PushedAt time.Time `json:"pushed_at"`
}

// noCILogged is the last published sha a no-CI line was logged for, by repository and task,
// so that the line is logged once per published sha, not on every pass.
var noCILogged = struct {
	sync.Mutex
	m map[[2]string]string
}{m: map[[2]string]string{}}

// findNoCIRuns lists in k.res.NoCI the published tasks with no CI run since their push past
// the CI start grace, and logs each once per published sha. The status hook keeps being polled
// for them, so a later CI result is recorded and applied as usual.
func (k *keeper) findNoCIRuns(ctx context.Context) error {
	tasks, err := k.Store.PublishedSummaries(ctx)
	if err != nil {
		return fmt.Errorf("list the published tasks to check them for a CI run: %w", err)
	}
	now := k.now()
	for _, t := range tasks {
		if g, _ := store.SplitTaskID(t.ID); k.Goal != "" && g != k.Goal {
			continue
		}
		if slices.Contains(k.pollFailed, t.ID) {
			continue // its failure is reported already
		}
		nr, ok, err := cistatus.NoRunSincePush(ctx, k.Store, t.ID, now, k.Cfg.CIStartGrace.Duration)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		k.res.NoCI = append(k.res.NoCI, NoCIRun{TaskID: t.ID, SHA: nr.SHA, PushedAt: nr.PushedAt})
		key := [2]string{k.Paths.Root, t.ID}
		noCILogged.Lock()
		same := noCILogged.m[key] == nr.SHA
		noCILogged.m[key] = nr.SHA
		noCILogged.Unlock()
		if !same {
			k.claims().Logf("%s: no CI run since the push at %s (%s); push it again with `mill task republish %s`",
				t.ID, strx.Short(nr.SHA), now.Sub(nr.PushedAt).Round(time.Second), t.ID)
		}
	}
	return nil
}
