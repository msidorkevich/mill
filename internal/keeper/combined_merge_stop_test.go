package keeper

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/syncer"
)

// cmsRedGate is red only when a.txt and b.txt are both merged: the check runs several probes.
const cmsRedGate = "! { test -f a.txt && test -f b.txt; }"

// cmsEnv is a combined check over tasks a and b whose re-check fetches are counted and whose
// clock moves a millisecond on every read, so that with a millisecond MergeRecheckInterval
// every probe after the first fetches again.
type cmsEnv struct {
	*combinedEnv
	bare    string
	fetches atomic.Int32
}

func cmsSetup(t *testing.T, checkCmd string, fetchErr error) *cmsEnv {
	t.Helper()
	e := &cmsEnv{combinedEnv: combinedSetup(t, checkCmd, []string{"a", "b"}, nil)}
	e.bare = strings.TrimSpace(git(t, e.root, "remote", "get-url", "origin"))
	var mu sync.Mutex
	now := time.Unix(1000, 0)
	e.o.Now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		now = now.Add(time.Millisecond)
		return now
	}
	e.o.MergeRecheckInterval = time.Millisecond
	e.o.Sleep = func(context.Context, time.Duration) error { return nil }
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		e.fetches.Add(1)
		if fetchErr != nil {
			return fetchErr
		}
		return gitx.Fetch(ctx, dir, remote)
	}
	return e
}

// cmsHead is the recorded head of task id.
func cmsHead(t *testing.T, e *cmsEnv, id string) string {
	t.Helper()
	br, err := e.o.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br.HeadSHA
}

// cmsMergingGate is gate wrapped so that its first run merges task a's head into main on the
// bare remote, as someone merging a during the check's first probe.
func cmsMergingGate(t *testing.T, e *cmsEnv, gate string) string {
	t.Helper()
	head := cmsHead(t, e, e.ids[0])
	git(t, e.root, "push", "-q", "origin", head+":refs/cms/a")
	marker := filepath.Join(t.TempDir(), "merged")
	return "if [ ! -e '" + marker + "' ]; then touch '" + marker + "' && git --git-dir='" + e.bare +
		"' update-ref refs/heads/main " + head + "; fi; " + gate
}

func cmsCheckedEvents(t *testing.T, e *cmsEnv) int {
	t.Helper()
	_, ok, err := e.o.Store.LatestEvent(context.Background(), "combined-checked")
	if err != nil {
		t.Fatal(err)
	}
	if ok {
		return 1
	}
	return 0
}

func TestCombinedCheckStopsWhenBranchMergesAfterFirstProbe(t *testing.T) {
	t.Parallel()
	e := cmsSetup(t, cmsRedGate, nil)
	e.o.Cfg.CheckCmd = cmsMergingGate(t, e, cmsRedGate)
	ctx := context.Background()
	a := e.ids[0]

	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	if !res.Ran || res.Passed || res.Verdict != "" || res.Culprit != "" || strings.Join(res.Stopped, " ") != a {
		t.Fatalf("result = %+v, want a stopped check without verdict naming %s\n%s", res, a, e.out)
	}
	want := "combined check: stopped, " + a + " merged during the check; the next pass rechecks"
	if !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	// The merge watcher may stop probe 1 itself, before it is recorded; probe 2 never runs.
	if strings.Contains(e.out.String(), "probe 2") || len(res.Probes) > 1 {
		t.Fatalf("probes = %+v, want at most probe 1 before the stop\n%s", res.Probes, e.out)
	}
	if n := e.fetches.Load(); n < 1 {
		t.Fatalf("re-check fetches = %d, want at least 1", n)
	}
	if n := cmsCheckedEvents(t, e); n != 0 {
		t.Fatalf("combined-checked events = %d, want none for a stopped check", n)
	}
	if claims := e.liveClaims(t); len(claims) != 0 {
		t.Fatalf("claims left after the stop: %+v", claims)
	}
	for _, id := range e.ids {
		tk, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskVerified || tk.Reason != "" {
			t.Fatalf("%s status = %s reason = %q, want verified with no reason", id, tk.Status, tk.Reason)
		}
	}
	if evs := e.events(t, "combined-conflict"); len(evs) != 0 {
		t.Fatalf("combined-conflict events = %d, want none", len(evs))
	}
	e.assertNoThrowaway(t)

	sr, err := syncer.Sync(ctx, syncer.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, Out: e.out, SkipCIStatus: true})
	if err != nil {
		t.Fatalf("Sync: %v\n%s", err, e.out)
	}
	if len(sr.Landed) != 1 || sr.Landed[0].TaskID != a {
		t.Fatalf("sync landed = %+v, want %s\n%s", sr.Landed, a, e.out)
	}
	if tk, err := e.o.Store.GetTask(ctx, a); err != nil || tk.Status != store.TaskLanded {
		t.Fatalf("%s = %+v, %v; want landed", a, tk, err)
	}
}

func TestCombinedCheckWithoutMergesRunsAllProbes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	// The check as before: no re-check fetch within the default interval.
	before := combinedSetup(t, cmsRedGate, []string{"a", "b"}, nil)
	want, err := Combined(ctx, before.o)
	if err != nil {
		t.Fatalf("Combined without re-checks: %v\n%s", err, before.out)
	}

	e := cmsSetup(t, cmsRedGate, nil)
	got, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	if len(got.Stopped) != 0 || strings.Contains(e.out.String(), "stopped") {
		t.Fatalf("stopped = %v, want none\n%s", got.Stopped, e.out)
	}
	if got.Verdict != "pair" || got.Verdict != want.Verdict || got.Passed != want.Passed {
		t.Fatalf("verdict = %q passed %v, want %q passed %v\n%s", got.Verdict, got.Passed, want.Verdict, want.Passed, e.out)
	}
	if got.Culprit != e.ids[1] || got.Partner != e.ids[0] {
		t.Fatalf("culprit %s partner %s, want %s and %s", got.Culprit, got.Partner, e.ids[1], e.ids[0])
	}
	gp, _ := json.Marshal(got.Probes)
	wp, _ := json.Marshal(want.Probes)
	if string(gp) != string(wp) {
		t.Fatalf("probes = %s, want %s", gp, wp)
	}
	// One fetch before each probe after the first, plus those of the merge watcher during probes.
	if n := e.fetches.Load(); int(n) < len(got.Probes)-1 {
		t.Fatalf("re-check fetches = %d, want at least one before each of the %d probes after the first", n, len(got.Probes)-1)
	}
	if n := cmsCheckedEvents(t, e); n != 1 {
		t.Fatalf("combined-checked events = %d, want 1", n)
	}
	if claims := e.liveClaims(t); len(claims) != 0 {
		t.Fatalf("claims left after the check: %+v", claims)
	}
}

func TestCombinedCheckFetchFailureIsAnError(t *testing.T) {
	t.Parallel()
	e := cmsSetup(t, cmsRedGate, errors.New("remote unreachable"))
	res, err := Combined(context.Background(), e.o)
	if err == nil || !strings.Contains(err.Error(), "fetch origin") || !strings.Contains(err.Error(), "remote unreachable") ||
		!strings.Contains(err.Error(), "next pass retries") {
		t.Fatalf("Combined = %+v, %v; want the failed fetch of origin with the retry wording\n%s", res, err, e.out)
	}
	if len(res.Stopped) != 0 || res.Verdict != "" {
		t.Fatalf("result = %+v, want neither stopped nor a verdict", res)
	}
	if n := cmsCheckedEvents(t, e); n != 0 {
		t.Fatalf("combined-checked events = %d, want none", n)
	}
	if claims := e.liveClaims(t); len(claims) != 0 {
		t.Fatalf("claims left after the failed fetch: %+v", claims)
	}
}
