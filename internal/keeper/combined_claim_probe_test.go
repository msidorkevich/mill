package keeper

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// claimProbeResult is the outcome of a combined check run in the background.
type claimProbeResult struct {
	res CombinedResult
	err error
}

// claimProbeSetup is a combined check of a and b with checkCmd, whose gate slots come from a
// Pipeline that polls every millisecond, and its progress in a writer safe to read meanwhile.
func claimProbeSetup(t *testing.T, checkCmd string) (*combinedEnv, *gateSlotPipelineWriter) {
	t.Helper()
	e := combinedSetup(t, checkCmd, []string{"a", "b"}, nil)
	out := &gateSlotPipelineWriter{}
	e.o.Out = out
	e.o.Pipeline = &pipeline.Pipeline{RestackGate: publish.RestackGate, Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Home: t.TempDir(),
		MaxParallelGates: 1, GateSlotPoll: gateSlotPipelinePoll}
	return e, out
}

// claimProbeRun runs Combined in the background; end closes when it returns.
func claimProbeRun(ctx context.Context, e *combinedEnv) (<-chan claimProbeResult, testenv.End) {
	done := make(chan claimProbeResult, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		res, err := Combined(ctx, e.o)
		done <- claimProbeResult{res, err}
	}()
	return done, testenv.End{What: "the combined check", C: ended}
}

// claimObserver opens the check's database as another mill process would, counting every
// claim's process as alive: the test binary runs no mill command.
func claimObserver(t *testing.T, e *combinedEnv) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), e.o.Paths.DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func claimsOn(t *testing.T, s *store.Store) map[string]store.TaskClaim {
	t.Helper()
	claims, err := s.ClaimedTasks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return claims
}

// restackBranch moves task id's branch as a restack would: a new commit on it, recorded as its
// head with the gate passed there. It returns the new head.
func restackBranch(t *testing.T, s *store.Store, id string) string {
	t.Helper()
	ctx := context.Background()
	br, err := s.GetBranch(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, br.Worktree, "restacked.txt", id+"\n", "restack "+id)
	br.HeadSHA, br.GateSHA = head, head
	if err := s.SetBranchHead(ctx, br); err != nil {
		t.Fatal(err)
	}
	return head
}

func branchHeads(t *testing.T, e *combinedEnv) map[string]string {
	t.Helper()
	heads := map[string]string{}
	for _, id := range e.ids {
		br, err := e.o.Store.GetBranch(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		heads[id] = br.HeadSHA
	}
	return heads
}

func TestCombinedMergeWhileProbeQueuedStopsCheckAndSkipsProbe(t *testing.T) {
	t.Parallel()
	e := cmsSetup(t, "true", nil)
	e.o.QueueWork = true
	e.o.GateSlotPoll = time.Millisecond
	a := e.ids[0]
	head := cmsHead(t, e, a)
	git(t, e.root, "push", "-q", "origin", head+":refs/cms/a")
	done, end := claimProbeRun(context.Background(), e.combinedEnv)
	c := queuedProbe(t, e.combinedEnv, end)
	git(t, e.root, "--git-dir="+e.bare, "update-ref", "refs/heads/main", head)

	r := testenv.Receive(t, "the end of the check after the merge", done)
	if r.err != nil || r.res.Verdict != "" || strings.Join(r.res.Stopped, " ") != a {
		t.Fatalf("Combined = %+v, %v, want a stopped check naming %s\n%s", r.res, r.err, a, e.out)
	}
	got, err := e.o.Store.CommandByID(context.Background(), c.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != store.CommandSkipped {
		t.Fatalf("probe command %d is %s, want %s", c.ID, got.State, store.CommandSkipped)
	}
	if refExists(t, e.combinedEnv, "refs/mill/combined/") {
		t.Fatal("refs/mill/combined/ still holds a ref after the check")
	}
}
