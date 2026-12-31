package keeper

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/testenv"
)

// cgcSetup is a combined check of a and b whose check_cmd appends a line to the returned
// counter file each time it runs.
func cgcSetup(t *testing.T) (*combinedEnv, string) {
	t.Helper()
	counter := filepath.Join(t.TempDir(), "runs")
	e := combinedSetup(t, "echo run >> '"+counter+"'", []string{"a", "b"}, nil)
	e.o.GateSlotPoll = time.Millisecond
	return e, counter
}

// cgcRuns is how many times check_cmd ran.
func cgcRuns(t *testing.T, counter string) int {
	t.Helper()
	b, err := os.ReadFile(counter)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(b), "\n")
}

// cgcMergedCommit is a commit whose tree is the merge of the tasks' branches: the tree the
// combined probe gates.
func cgcMergedCommit(t *testing.T, e *combinedEnv) string {
	t.Helper()
	var heads []string
	for _, id := range e.ids {
		br, err := e.o.Store.GetBranch(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		heads = append(heads, br.HeadSHA)
	}
	tree := strings.TrimSpace(git(t, e.root, append([]string{"merge-tree", "--write-tree"}, heads...)...))
	base := strings.TrimSpace(git(t, e.root, "rev-parse", "main"))
	return strings.TrimSpace(git(t, e.root, "commit-tree", tree, "-p", base, "-m", "task gate of the merged tree"))
}

func cgcDeps(t *testing.T, e *combinedEnv) gatecmd.Deps {
	return gatecmd.Deps{Store: e.o.Store, Config: func() config.Config { return e.o.Cfg }, Paths: e.o.Paths,
		Host: host.NewExec(), Home: t.TempDir()}
}

func cgcInput(e *combinedEnv, commit, logDir string) gatecmd.Input {
	return gatecmd.Input{Commit: commit, Root: e.root, TaskID: e.ids[0],
		Cmds:        strx.NonEmpty([]string{e.o.Cfg.CheckCmd}),
		Fingerprint: store.GateFingerprint(e.o.Cfg.CheckCmd, nil, e.o.Cfg.GateEnv, e.o.Cfg.TestReports),
		Label:       "task gate", LogDir: logDir}
}

func TestCombinedProbeAndTaskGateRunCheckOnce(t *testing.T) {
	t.Parallel()
	e, counter := cgcSetup(t)
	ctx := context.Background()
	out, err := gatecmd.RunSpec(ctx, cgcDeps(t, e), cgcInput(e, cgcMergedCommit(t, e), t.TempDir()), gatecmd.Hooks{Prefix: "task gate"})
	if err != nil || !out.Result.Passed {
		t.Fatalf("task gate = %+v, %v", out.Result, err)
	}
	if n := cgcRuns(t, counter); n != 1 {
		t.Fatalf("check_cmd ran %d times for the task gate, want 1", n)
	}
	res, err := Combined(ctx, e.o)
	if err != nil || !res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", res, err, e.out)
	}
	if n := cgcRuns(t, counter); n != 1 {
		t.Fatalf("check_cmd ran %d times for the task gate and the combined probe of one tree, want 1\n%s", n, e.out)
	}
}

func TestQueuedCombinedProbeHoldsNoClaim(t *testing.T) {
	t.Parallel()
	e, counter := cgcSetup(t)
	e.o.QueueWork = true
	done, end := claimProbeRun(context.Background(), e)
	cmd := queuedProbe(t, e, end)
	if claims := claimsOn(t, claimObserver(t, e)); len(claims) != 0 {
		t.Fatalf("claims %v are held while the combined probe is queued, want none", claims)
	}
	if n := cgcRuns(t, counter); n != 0 {
		t.Fatalf("check_cmd ran %d times with no executor, want 0", n)
	}

	stop := make(chan struct{})
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		runQueuedGates(t, e, stop)
	}()
	t.Cleanup(func() {
		close(stop)
		<-stopped
	})
	var got claimProbeResult
	testenv.EventuallyUntil(t, fmt.Sprintf("the verdict of the combined check after executing gate command %d", cmd.ID), func() bool {
		select {
		case got = <-done:
			return true
		default:
			return false
		}
	}, end)
	if got.err != nil || !got.res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", got.res, got.err, e.out)
	}
	if n := cgcRuns(t, counter); n != 1 {
		t.Fatalf("check_cmd ran %d times, want 1", n)
	}
}
