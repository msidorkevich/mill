package cli

import (
	"bytes"
	"context"
	"os"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
)

// ktwPublishedRepo returns a repository whose goals g1 and g2 a `mill run` without watching
// has run and published (publish = "auto"), so a later run only watches them.
func ktwPublishedRepo(t *testing.T) string {
	t.Helper()
	root := opsRunRepo(t, "publish = \"auto\"\n", 1)
	addRemote(t, root)
	if r := runEnv(t, root, opsCmdEnv(""), "run"); r.code != ExitOK {
		t.Fatalf("run to publish g1 and g2: %+v", r)
	}
	return root
}

// ktwIdle is a merge or CI poll wait that lasts until ctx ends: the run's merge timer and CI
// poll run their first round only, so only the run's loop starts later keeper passes.
func ktwIdle(ctx context.Context, _ time.Duration) bool {
	<-ctx.Done()
	return false
}

// ktwRunWatch runs mill in root as `mill run` runs when it watches, with the keep wait of its
// loop, the merge timer's wait and the clock given (a nil merge wait is ktwIdle). The CI poll
// runs its first round only.
func ktwRunWatch(t *testing.T, ctx context.Context, root string, wait, merge func(context.Context, time.Duration) bool, now func() time.Time, args ...string) result {
	t.Helper()
	if merge == nil {
		merge = ktwIdle
	}
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
		KeepWait: wait, MergeWait: merge, CIPollWait: ktwIdle, Now: now, RunWatch: true}
	code := Run(ctx, env, args)
	return result{code: code, stdout: out.String(), stderr: errb.String()}
}

// ktwPrependConfig puts lines at the top of the config of the repository at root.
func ktwPrependConfig(t *testing.T, root, lines string) {
	t.Helper()
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, append([]byte(lines), raw...), 0o644); err != nil {
		t.Fatal(err)
	}
}
