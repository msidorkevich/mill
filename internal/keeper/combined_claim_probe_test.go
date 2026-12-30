package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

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

func TestCombinedQueuedForSlotHoldsNoClaims(t *testing.T) {
	t.Parallel()
	e, out := claimProbeSetup(t, "true")
	obs := claimObserver(t, e)
	release := gateSlotPipelineHold(t, e.o.Store)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, end := claimProbeRun(ctx, e)
	testenv.EventuallyUntil(t, "the combined check to wait for a gate slot", func() bool {
		return strings.Contains(out.String(), "waits for a free gate slot")
	}, end)

	if claims := claimsOn(t, obs); len(claims) != 0 {
		t.Fatalf("the combined check holds claims while it waits for a gate slot: %+v", claims)
	}
	// Without claims, the dashboard tells that the check runs from the process its
	// combined-started event names.
	ev, ok, err := obs.LatestEvent(context.Background(), "combined-started")
	if err != nil || !ok {
		t.Fatalf("combined-started = %v, %v; want the event of the waiting check", ok, err)
	}
	var runner store.Claimer
	if err := json.Unmarshal(ev.Data, &runner); err != nil {
		t.Fatal(err)
	}
	if runner.PID != os.Getpid() || runner.Owner == "" {
		t.Fatalf("combined-started names process %+v, want this process (pid %d) with its claimer's owner: %s", runner, os.Getpid(), ev.Data)
	}
	if alive, err := obs.ClaimerAlive(context.Background(), runner); err != nil || !alive {
		t.Fatalf("ClaimerAlive(%+v) = %v, %v; want the waiting check's process alive", runner, alive, err)
	}
	other := store.NewClaimer("restack")
	if err := obs.ClaimTasks(context.Background(), other, []string{e.ids[1]}); err != nil {
		t.Fatalf("claim %s while the combined check waits for a slot: %v", e.ids[1], err)
	}
	restackBranch(t, obs, e.ids[1])
	if err := obs.ReleaseClaims(context.Background(), other, []string{e.ids[1]}); err != nil {
		t.Fatal(err)
	}

	cancel()
	r := testenv.Receive(t, "the end of the cancelled combined check", done)
	if r.err == nil {
		t.Fatalf("Combined = %+v, want the cancelled wait for a gate slot\n%s", r.res, out)
	}
	release()
	if claims := claimsOn(t, obs); len(claims) != 0 {
		t.Fatalf("claims left after the check: %+v", claims)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedBranchMovedWhileQueuedRecordsNoResult(t *testing.T) {
	t.Parallel()
	e, out := claimProbeSetup(t, "true")
	obs := claimObserver(t, e)
	oldHeads := branchHeads(t, e)
	base := strings.TrimSpace(git(t, e.root, "rev-parse", "refs/remotes/origin/main"))
	release := gateSlotPipelineHold(t, e.o.Store)
	done, end := claimProbeRun(context.Background(), e)
	testenv.EventuallyUntil(t, "the combined check to wait for a gate slot", func() bool {
		return strings.Contains(out.String(), "waits for a free gate slot")
	}, end)
	other := store.NewClaimer("restack")
	if err := obs.ClaimTasks(context.Background(), other, []string{e.ids[1]}); err != nil {
		t.Fatal(err)
	}
	restackBranch(t, obs, e.ids[1])
	if err := obs.ReleaseClaims(context.Background(), other, []string{e.ids[1]}); err != nil {
		t.Fatal(err)
	}
	release()

	r := testenv.Receive(t, "the end of the combined check", done)
	if r.err != nil || r.res.Passed || r.res.Verdict != "" {
		t.Fatalf("Combined = %+v, %v; want a check that ends without a verdict\n%s", r.res, r.err, out)
	}
	want := "combined check: " + e.ids[1] + " moved while it waited for a gate slot; checked again next pass"
	if !strings.Contains(out.String(), want) {
		t.Fatalf("log lacks %q:\n%s", want, out)
	}
	if _, ok := latestEventData(t, e, "combined-checked"); ok {
		t.Fatalf("combined-checked recorded for a check whose branch moved\n%s", out)
	}
	if d, ok := latestEventData(t, e, "combined-stopped"); !ok || !strings.Contains(d["reason"].(string), e.ids[1]+" moved") {
		t.Fatalf("combined-stopped = %v (found %v), want a reason naming %s", d, ok, e.ids[1])
	}
	covered, err := e.o.Store.GreenCombinedCovers(context.Background(), oldHeads, base)
	if err != nil || covered {
		t.Fatalf("GreenCombinedCovers(old heads) = %v, %v; want no green result for the old heads", covered, err)
	}
	if claims := claimsOn(t, obs); len(claims) != 0 {
		t.Fatalf("claims left after the check: %+v", claims)
	}
	gateSlotPipelineHold(t, e.o.Store)()
	e.assertNoThrowaway(t)
}

func TestCombinedBranchBusyAtProbeRecordsNoResult(t *testing.T) {
	t.Parallel()
	e, out := claimProbeSetup(t, "true")
	// The check counts the test binary's claims as alive, as it would another mill's.
	obs := claimObserver(t, e)
	e.o.Store, e.o.Pipeline.Store = obs, obs
	release := gateSlotPipelineHold(t, obs)
	done, end := claimProbeRun(context.Background(), e)
	testenv.EventuallyUntil(t, "the combined check to wait for a gate slot", func() bool {
		return strings.Contains(out.String(), "waits for a free gate slot")
	}, end)
	other := store.NewClaimer("restack")
	if err := obs.ClaimTasks(context.Background(), other, []string{e.ids[1]}); err != nil {
		t.Fatal(err)
	}
	release()

	r := testenv.Receive(t, "the end of the combined check", done)
	if r.err != nil || r.res.Passed || r.res.Verdict != "" {
		t.Fatalf("Combined = %+v, %v; want a check that ends without a verdict\n%s", r.res, r.err, out)
	}
	if want := "combined check: " + e.ids[1] + " is busy"; !strings.Contains(out.String(), want) {
		t.Fatalf("log lacks %q:\n%s", want, out)
	}
	if _, ok := latestEventData(t, e, "combined-checked"); ok {
		t.Fatalf("combined-checked recorded for a check whose branch was busy\n%s", out)
	}
	claims := claimsOn(t, obs)
	if c, ok := claims[e.ids[1]]; !ok || c.Owner != other.Owner || len(claims) != 1 {
		t.Fatalf("claims after the check = %+v, want only the other claimer's on %s", claims, e.ids[1])
	}
	if err := obs.ReleaseClaims(context.Background(), other, []string{e.ids[1]}); err != nil {
		t.Fatal(err)
	}
	gateSlotPipelineHold(t, obs)()
	e.assertNoThrowaway(t)
}

func TestCombinedProbeHoldsClaimsWhileRunning(t *testing.T) {
	t.Parallel()
	latch := newClaimActivityLatch(t)
	e, out := claimProbeSetup(t, latch.script())
	obs := claimObserver(t, e)
	done, end := claimProbeRun(context.Background(), e)
	testenv.EventuallyUntil(t, "the probe's check_cmd to start", func() bool {
		_, err := os.Stat(latch.started)
		return err == nil
	}, end)

	claims := claimsOn(t, obs)
	for _, id := range e.ids {
		c, ok := claims[id]
		if !ok {
			t.Fatalf("%s is not claimed while its probe runs; claims = %+v\n%s", id, claims, out)
		}
		if !strings.HasSuffix(c.Activity, ": combined check") {
			t.Fatalf("claim on %s does %q, want the combined check", id, c.Activity)
		}
	}
	if err := obs.ClaimTasks(context.Background(), store.NewClaimer("restack"), []string{e.ids[0]}); !errors.As(err, new(*store.BusyError)) {
		t.Fatalf("claim %s during its probe: err = %v, want busy", e.ids[0], err)
	}

	latch.open(t)
	r := testenv.Receive(t, "the end of the combined check", done)
	if r.err != nil || !r.res.Ran || !r.res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", r.res, r.err, out)
	}
	if claims := claimsOn(t, obs); len(claims) != 0 {
		t.Fatalf("claims left after the probe: %+v", claims)
	}
	e.assertNoThrowaway(t)
}
