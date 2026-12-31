package keeper

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

type combinedEnv struct {
	o      Options
	out    *bytes.Buffer
	root   string
	wtRoot string
	goal   string
	ids    []string
}

// combinedSetup creates a repo with a bare remote and one goal whose independent tasks are
// verified; each task's branch adds <task>.txt with the given content (default "x"), and its
// gate ran at its head. checkCmd is the gate.
func combinedSetup(t *testing.T, checkCmd string, locals []string, content map[string]string) *combinedEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	git(t, root, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".mill/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", ".gitignore")
	base := writeCommit(t, root, "shared.txt", original, "init")
	bare := filepath.Join(t.TempDir(), "remote.git")
	git(t, root, "init", "-q", "--bare", bare)
	git(t, root, "remote", "add", "origin", bare)
	git(t, root, "push", "-q", "origin", "main")
	git(t, root, "fetch", "-q", "origin")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "combine"}
	for _, l := range locals {
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: l, Title: "Task " + l, Kind: "implement", Spec: "add " + l,
			Acceptance: []string{l + " exists"}, Owns: []string{}, Size: "S"})
	}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "combine", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	e := &combinedEnv{root: root, goal: g.ID, wtRoot: t.TempDir(), out: &bytes.Buffer{}}
	for _, l := range locals {
		id := store.TaskID(g.ID, l)
		wt := filepath.Join(t.TempDir(), l)
		name := "mill/" + id
		git(t, root, "worktree", "add", "-q", "-b", name, wt, base)
		c, ok := content[l]
		if !ok {
			c = "x\n"
		}
		head := writeCommit(t, wt, l+".txt", c, "add "+l)
		if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: "main", BaseSHA: base, StartSHA: base,
			HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, id, store.TaskVerified)
		e.ids = append(e.ids, id)
	}

	cfg := config.Default()
	cfg.PublishStacked = true // these tests publish children stacked on their parents' reviews
	cfg.CheckCmd = checkCmd
	cfg.WorktreeRoot = e.wtRoot
	// A timeout a slow machine can reach turns it into a red gate.
	cfg.GateTimeout = config.Duration{Duration: commandTimeout}
	cfg.HookTimeout = config.Duration{Duration: commandTimeout}
	e.o = Options{Store: s, Cfg: cfg, Paths: paths, Host: host.NewExec(), Out: e.out}
	return e
}

// assertNoThrowaway checks no combined-check worktree is left on disk or in git's list.
func (e *combinedEnv) assertNoThrowaway(t *testing.T) {
	t.Helper()
	dir := e.o.Cfg.Worktrees(e.root, "")
	list := git(t, e.root, "worktree", "list", "--porcelain")
	if strings.Contains(list, filepath.Join(dir, "combined-")) || strings.Contains(list, filepath.Join(dir, ".")) {
		t.Fatalf("throwaway worktree still listed:\n%s", list)
	}
	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, en := range entries {
		if strings.HasPrefix(en.Name(), "combined-") || strings.HasPrefix(en.Name(), ".") {
			t.Fatalf("throwaway worktree %s left in %s", en.Name(), dir)
		}
	}
}

func (e *combinedEnv) events(t *testing.T, kind string) []store.Event {
	t.Helper()
	var out []store.Event
	for _, id := range e.ids {
		evs, err := e.o.Store.TaskEvents(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		for _, ev := range evs {
			if ev.Kind == kind {
				out = append(out, ev)
			}
		}
	}
	return out
}

func TestCombinedFindsSemanticConflictPair(t *testing.T) {
	t.Parallel()
	// Each branch alone is green; a and c together are red.
	e := combinedSetup(t, "! { test -f a.txt && test -f c.txt; }", []string{"a", "b", "c", "d"}, nil)
	ctx := context.Background()
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	a, c := e.ids[0], e.ids[2]
	if !res.Ran || res.Passed || res.Culprit != c || res.Partner != a {
		t.Fatalf("result = %+v, want culprit %s partner %s\nlog:\n%s", res, c, a, e.out)
	}
	if strings.Join(res.Branches, " ") != strings.Join(e.ids, " ") {
		t.Fatalf("branches = %v, want %v", res.Branches, e.ids)
	}
	if !strings.Contains(res.Failed, "test -f a.txt") || len(res.Probes) < 3 {
		t.Fatalf("failed = %q, probes = %d", res.Failed, len(res.Probes))
	}
	evs := e.events(t, "combined-conflict")
	if len(evs) != 1 {
		t.Fatalf("combined-conflict events = %d, want 1", len(evs))
	}
	var data struct {
		Tasks []string `json:"tasks"`
	}
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Tasks) != 2 || !strings.Contains(strings.Join(data.Tasks, " "), a) || !strings.Contains(strings.Join(data.Tasks, " "), c) {
		t.Fatalf("event tasks = %v, want %s and %s", data.Tasks, a, c)
	}
	for _, id := range e.ids {
		task, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != store.TaskVerified {
			t.Fatalf("%s status = %s, want verified", id, task.Status)
		}
		paired := id == a || id == c
		if paired != strings.Contains(task.Reason, "combined check") {
			t.Fatalf("%s reason = %q (paired %v)", id, task.Reason, paired)
		}
	}
	e.assertNoThrowaway(t)
}

func TestCombinedFindsSemanticConflictBetweenTwoBranches(t *testing.T) {
	t.Parallel()
	// Each branch is green with the gate alone; merged together they are red.
	e := combinedSetup(t, "! { test -f a.txt && test -f b.txt; }", []string{"a", "b"}, nil)
	ctx := context.Background()
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	a, b := e.ids[0], e.ids[1]
	if !res.Ran || res.Passed || res.Culprit != b || res.Partner != a {
		t.Fatalf("result = %+v, want culprit %s partner %s\nlog:\n%s", res, b, a, e.out)
	}
	evs := e.events(t, "combined-conflict")
	if len(evs) != 1 {
		t.Fatalf("combined-conflict events = %d, want 1", len(evs))
	}
	var data struct {
		Tasks []string `json:"tasks"`
	}
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if strings.Join(data.Tasks, " ") != a+" "+b {
		t.Fatalf("event tasks = %v, want %s and %s", data.Tasks, a, b)
	}
	for _, id := range e.ids {
		task, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if task.Status != store.TaskVerified || !strings.Contains(task.Reason, "combined check") {
			t.Fatalf("%s status = %s reason = %q, want verified with a combined-check reason", id, task.Status, task.Reason)
		}
	}
	e.assertNoThrowaway(t)
}

func TestCombinedTreatsMergeConflictAsRed(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	ctx := context.Background()
	// Both branches also edit shared.txt differently.
	for i, side := range []string{taskSide, mainSide} {
		br, err := e.o.Store.GetBranch(ctx, e.ids[i])
		if err != nil {
			t.Fatal(err)
		}
		br.HeadSHA = writeCommit(t, br.Worktree, "shared.txt", side, "edit shared")
		br.GateSHA = br.HeadSHA
		if err := e.o.Store.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
	}
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if res.Passed || res.Culprit != e.ids[1] || res.Partner != e.ids[0] || !strings.Contains(res.Failed, "merge conflict") {
		t.Fatalf("result = %+v", res)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedPassesCompatibleBranches(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "test -f shared.txt", []string{"a", "b", "c"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if !res.Ran || !res.Passed || res.Culprit != "" || len(res.Probes) != 1 {
		t.Fatalf("result = %+v", res)
	}
	if evs := e.events(t, "combined-conflict"); len(evs) != 0 {
		t.Fatalf("combined-conflict events = %d, want none", len(evs))
	}
	e.assertNoThrowaway(t)
}

func TestCombinedReportsCulpritRedWithBaseAlone(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "! test -f b.txt", []string{"a", "b"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	if res.Passed || res.Verdict != "alone" || res.Culprit != e.ids[1] || res.Partner != "" || res.Failed == "" {
		t.Fatalf("result = %+v", res)
	}
	if evs := e.events(t, "combined-conflict"); len(evs) != 0 {
		t.Fatalf("combined-conflict events = %d, want none", len(evs))
	}
	e.assertNoThrowaway(t)
}

func TestCombinedDoesNotRunWithFewerThanTwoReadyBranches(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "false", []string{"a", "b"}, nil)
	ctx := context.Background()
	// b's gate did not run at its head, so it is not ready.
	br, err := e.o.Store.GetBranch(ctx, e.ids[1])
	if err != nil {
		t.Fatal(err)
	}
	br.GateSHA = ""
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v", err)
	}
	if res.Ran || res.Passed || len(res.Probes) != 0 || len(res.Branches) != 1 {
		t.Fatalf("result = %+v, want not run", res)
	}
	e.assertNoThrowaway(t)
}

// failingHost cannot start any process; it cancels cancel first when set. name is its host
// kind, "failing" when empty; "exec" leaves the gate no other host to fall back to.
type failingHost struct {
	cancel context.CancelFunc
	name   string
}

func (h failingHost) Name() string { return cmp.Or(h.name, "failing") }
func (h failingHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	if h.cancel != nil {
		h.cancel()
	}
	return nil, errors.New("no such host")
}

func TestCombinedFailsWhenGateCannotRun(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	e.o.Host = failingHost{name: "exec"}
	res, err := Combined(context.Background(), e.o)
	if err == nil || res.Passed {
		t.Fatalf("result = %+v, err = %v; want an error", res, err)
	}
	if !strings.Contains(err.Error(), "could not run") {
		t.Fatalf("err = %v", err)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedFailsWithoutChecks(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "", []string{"a", "b"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err == nil || res.Passed {
		t.Fatalf("result = %+v, err = %v; want an error", res, err)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedRemovesWorktreeOnCancellation(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.o.Host = failingHost{cancel: cancel}
	res, err := Combined(ctx, e.o)
	if err == nil || res.Passed {
		t.Fatalf("result = %+v, err = %v; want an error", res, err)
	}
	e.assertNoThrowaway(t)
}

// countingGate returns a check command that appends a line to a counter file per gate run, and
// a function reading how many runs happened.
func countingGate(t *testing.T, tail string) (string, func() int) {
	t.Helper()
	counter := filepath.Join(t.TempDir(), "runs")
	return "echo run >> " + counter + "; " + tail, func() int {
		b, err := os.ReadFile(counter)
		if errors.Is(err, os.ErrNotExist) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "\n")
	}
}

func TestCombinedSkipsGateWhenNothingChanged(t *testing.T) {
	t.Parallel()
	cmd, runs := countingGate(t, "true")
	e := combinedSetup(t, cmd, []string{"a", "b"}, nil)
	ctx := context.Background()
	first, err := Combined(ctx, e.o)
	if err != nil || !first.Passed || first.Cached {
		t.Fatalf("first = %+v, err %v", first, err)
	}
	after := runs()
	e.out.Reset()
	second, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatal(err)
	}
	if !second.Ran || !second.Passed || !second.Cached || runs() != after {
		t.Fatalf("second = %+v, gate runs %d -> %d", second, after, runs())
	}
	if !strings.Contains(e.out.String(), "combined check: unchanged since the last check (green)") {
		t.Fatalf("log:\n%s", e.out)
	}
	if strings.Join(second.Branches, " ") != strings.Join(e.ids, " ") {
		t.Fatalf("branches = %v", second.Branches)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedRecordsCheckedEvent(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	ctx := context.Background()
	if _, err := Combined(ctx, e.o); err != nil {
		t.Fatal(err)
	}
	ev, ok, err := e.o.Store.LatestEvent(ctx, "combined-checked")
	if err != nil || !ok {
		t.Fatalf("latest = %v, %v", ok, err)
	}
	var d struct {
		Fingerprint string   `json:"fingerprint"`
		Branches    []string `json:"branches"`
		Result      string   `json:"result"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Fingerprint == "" || d.Result != "green" || len(d.Branches) != 2 || ev.TaskID != "" {
		t.Fatalf("event = %+v task %q", d, ev.TaskID)
	}
	if _, ok, err := e.o.Store.LatestEvent(ctx, "no-such-kind"); ok || err != nil {
		t.Fatalf("missing kind: %v, %v", ok, err)
	}
}

func TestCombinedRunsAgainWhenReadySetOrBaseChanges(t *testing.T) {
	t.Parallel()
	cmd, runs := countingGate(t, "true")
	e := combinedSetup(t, cmd, []string{"a", "b", "c"}, nil)
	ctx := context.Background()
	// wantRun says the combined check runs again; wantGate says its gate runs its commands, which
	// it does not for a merged tree whose pass is already recorded (the gate reuses that pass).
	step := func(name string, wantRun, wantGate bool) {
		t.Helper()
		before := runs()
		res, err := Combined(ctx, e.o)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if wantGate != (runs() > before) || res.Cached == wantRun || !res.Ran {
			t.Fatalf("%s: result %+v, gate runs %d -> %d, want run=%v gate=%v", name, res, before, runs(), wantRun, wantGate)
		}
	}
	step("first", true, true)
	step("unchanged", false, false)

	// A new commit on a ready branch.
	br, err := e.o.Store.GetBranch(ctx, e.ids[0])
	if err != nil {
		t.Fatal(err)
	}
	orig := br
	br.HeadSHA = writeCommit(t, br.Worktree, "more.txt", "y\n", "more")
	br.GateSHA = br.HeadSHA
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	step("new head", true, true)
	step("unchanged again", false, false)

	// A branch leaves the ready set.
	left, err := e.o.Store.GetBranch(ctx, e.ids[2])
	if err != nil {
		t.Fatal(err)
	}
	left.GateSHA = "stale"
	if err := e.o.Store.SaveBranch(ctx, left); err != nil {
		t.Fatal(err)
	}
	step("branch left", true, true)

	// It joins again.
	left.GateSHA = left.HeadSHA
	if err := e.o.Store.SaveBranch(ctx, left); err != nil {
		t.Fatal(err)
	}
	step("branch joined", true, false)
	step("unchanged third", false, false)

	// A new base tip.
	writeCommit(t, e.root, "base2.txt", "z\n", "move base")
	git(t, e.root, "push", "-q", "origin", "main")
	git(t, e.root, "fetch", "-q", "origin")
	step("new base", true, true)
	_ = orig
}

func TestCombinedCachedRedKeepsCulpritPartnerAndFlags(t *testing.T) {
	t.Parallel()
	cmd, runs := countingGate(t, "! { test -f a.txt && test -f b.txt; }")
	e := combinedSetup(t, cmd, []string{"a", "b"}, nil)
	ctx := context.Background()
	if _, err := Combined(ctx, e.o); err != nil {
		t.Fatal(err)
	}
	after := runs()
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatal(err)
	}
	a, b := e.ids[0], e.ids[1]
	if !res.Cached || res.Passed || res.Culprit != b || res.Partner != a || res.Failed == "" || runs() != after {
		t.Fatalf("cached = %+v, gate runs %d -> %d", res, after, runs())
	}
	if !strings.Contains(e.out.String(), "unchanged since the last check (red: "+b+"/"+a+")") {
		t.Fatalf("log:\n%s", e.out)
	}
	for _, id := range e.ids {
		task, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(task.Reason, "combined check") {
			t.Fatalf("%s lost its combined-check reason: %q", id, task.Reason)
		}
	}
}

func TestCombinedForceRunsDespiteUnchangedFingerprint(t *testing.T) {
	t.Parallel()
	cmd, runs := countingGate(t, "true")
	e := combinedSetup(t, cmd, []string{"a", "b"}, nil)
	ctx := context.Background()
	if _, err := Combined(ctx, e.o); err != nil {
		t.Fatal(err)
	}
	after := runs()
	e.o.Force = true
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatal(err)
	}
	// The forced check runs again; its gate reuses the recorded pass of the same merged tree.
	if res.Cached || !res.Ran || !res.Passed || len(res.Probes) == 0 || runs() != after {
		t.Fatalf("forced = %+v, gate runs %d -> %d", res, after, runs())
	}
}

// liveClaims reads the live claims, as `mill watch` would. The test binary does not run a
// mill command, so the observer counts every claim's process as alive.
func (e *combinedEnv) liveClaims(t *testing.T) map[string]store.TaskClaim {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, e.o.Paths.DB, store.Options{ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	return claims
}

func TestCombinedHoldsNoClaimWhileItsGateRuns(t *testing.T) {
	t.Parallel()
	l := newClaimActivityLatch(t)
	e := combinedSetup(t, l.script(), []string{"a", "b"}, nil)
	// The gate is held until the test releases it: a timeout a slow machine can reach would
	// turn it into a red gate, because the gate's clock runs while the test reads the claims.
	e.o.Cfg.GateTimeout = config.Duration{Duration: commandTimeout}
	h := &nameHost{}
	e.o.Host = h
	type result struct {
		res CombinedResult
		err error
	}
	done := make(chan result, 1)
	go func() {
		res, err := Combined(context.Background(), e.o)
		done <- result{res, err}
	}()

	l.wait(t)
	claims := e.liveClaims(t)
	l.open(t)
	r := <-done
	if r.err != nil || !r.res.Ran || !r.res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", r.res, r.err, e.out)
	}
	// The probe's gate runs with no task claim held: the check claims the branches only to act
	// on the verdict.
	if len(claims) != 0 {
		t.Fatalf("claims while the combined check's gate runs = %+v, want none", claims)
	}
	if after := e.liveClaims(t); len(after) != 0 {
		t.Fatalf("claims left after the combined check: %+v", after)
	}
	// A red probe is re-run once before the bisect, so the gate may run more than once; every
	// gate run must still be named for the combined check.
	names := h.started()
	if len(names) == 0 {
		t.Fatalf("no gate ran during the combined check\n%s", e.out)
	}
	for _, name := range names {
		if !strings.HasPrefix(name, "combined check ") {
			t.Fatalf("gate names = %q, want every gate named combined check N", names)
		}
	}
}
