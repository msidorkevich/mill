package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// gcT0 is when the old work of the gc tests settled; gcNow is the clock gc runs with, 30 days
// later, so the default 14-day retention puts the cutoff at gcT0 + 16 days.
var (
	gcT0  = time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	gcNow = gcT0.Add(30 * 24 * time.Hour)
)

// gcFinalLine matches the last line of plain gc output.
var gcFinalLine = regexp.MustCompile(`(?m)^(freed|would free) [0-9.]+ [KMGTP]?B: (\d+) run directories, (\d+) gate results\n\z`)

// gcRepo is an initialised repository and a store on it whose clock reads *clock.
func gcRepo(t *testing.T) (string, *store.Store, *time.Time) {
	t.Helper()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	clock := gcT0
	s, err := store.Open(context.Background(), project.PathsAt(root).DB, store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return root, s, &clock
}

// gcGoal creates goal g1 with the given local task ids and returns its id.
func gcGoal(t *testing.T, s *store.Store, locals ...string) string {
	t.Helper()
	ctx := context.Background()
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	var specs []taskspec.Spec
	for _, l := range locals {
		specs = append(specs, taskspec.Spec{ID: l, Title: l, Kind: "implement", Spec: "s", Size: "S", Complexity: "low"})
	}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Tasks: specs}); err != nil {
		t.Fatal(err)
	}
	return g.ID
}

// gcStatus moves pending task id to status at time at, through the allowed transitions.
func gcStatus(t *testing.T, s *store.Store, clock *time.Time, at time.Time, id, status string) {
	t.Helper()
	*clock = at
	steps := map[string][]string{
		store.TaskBlocked:   {store.TaskRunning, store.TaskBlocked},
		store.TaskPublished: {store.TaskRunning, store.TaskVerified, store.TaskPublished},
		store.TaskLanded:    {store.TaskRunning, store.TaskVerified, store.TaskPublished, store.TaskLanded},
	}[status]
	for _, st := range steps {
		phase := ""
		if st == store.TaskRunning {
			phase = store.PhaseImplement
		}
		if err := s.SetTaskStatus(context.Background(), id, st, phase, ""); err != nil {
			t.Fatal(err)
		}
	}
}

// gcLog writes a log file of n bytes in .mill/runs/<rel>/a1/ and returns the directory
// .mill/runs/<rel>.
func gcLog(t *testing.T, root, rel string, n int) string {
	t.Helper()
	dir := filepath.Join(project.PathsAt(root).Runs, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Join(dir, "a1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "a1", "agent.log"), make([]byte, n), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

func gcRun(t *testing.T, root string, args ...string) result {
	t.Helper()
	return runEnv(t, root, Env{Now: func() time.Time { return gcNow }}, append([]string{"gc"}, args...)...)
}

func gcExists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// gcGateRows counts every stored gate result.
func gcGateRows(t *testing.T, s *store.Store) int {
	t.Helper()
	n, _, err := s.GateResultsBefore(context.Background(), gcNow.Add(1000*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	return n
}

// gcSeedMixed seeds goal g1 with a task landed at gcT0 (old), one landed after the cutoff
// (new), a published and a blocked task, a goal-less task landed at gcT0 (solo), each with a
// run directory, and two gate results: one passed at gcT0, one after the cutoff.
func gcSeedMixed(t *testing.T, root string, s *store.Store, clock *time.Time) string {
	t.Helper()
	ctx := context.Background()
	g := gcGoal(t, s, "old", "new", "pub", "blk")
	if err := s.CreateTask(ctx, taskspec.Spec{ID: "solo", Title: "solo", Kind: "implement", Spec: "s", Size: "S"}); err != nil {
		t.Fatal(err)
	}
	gcStatus(t, s, clock, gcT0, g+"/old", store.TaskLanded)
	gcStatus(t, s, clock, gcT0, "solo", store.TaskLanded)
	gcStatus(t, s, clock, gcT0, g+"/pub", store.TaskPublished)
	gcStatus(t, s, clock, gcT0, g+"/blk", store.TaskBlocked)
	if err := s.RecordGatePass(ctx, "tree-old", "fp", g+"/old", json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	gcStatus(t, s, clock, gcT0.Add(20*24*time.Hour), g+"/new", store.TaskLanded)
	if err := s.RecordGatePass(ctx, "tree-new", "fp", g+"/new", json.RawMessage(`{"ok":true}`)); err != nil {
		t.Fatal(err)
	}
	for _, l := range []string{"old", "new", "pub", "blk"} {
		gcLog(t, root, g+"/"+l, 1000)
	}
	gcLog(t, root, "solo", 2000)
	return g
}

func TestGCRemovesRunDirOfTaskLandedBeforeRetention(t *testing.T) {
	t.Parallel()
	root, s, clock := gcRepo(t)
	g := gcSeedMixed(t, root, s, clock)
	runs := project.PathsAt(root).Runs

	r := gcRun(t, root)
	if r.code != ExitOK {
		t.Fatalf("gc: %+v", r)
	}
	for _, rel := range []string{g + "/old", "solo"} {
		if gcExists(t, filepath.Join(runs, rel)) {
			t.Errorf("%s survived gc", rel)
		}
		if !strings.Contains(r.stdout, "removed "+filepath.Join(".mill", "runs", rel)+" (") {
			t.Errorf("output does not list %s:\n%s", rel, r.stdout)
		}
	}
	for _, rel := range []string{g, g + "/new", g + "/pub", g + "/blk"} {
		if !gcExists(t, filepath.Join(runs, rel)) {
			t.Errorf("gc removed %s", rel)
		}
	}
	m := gcFinalLine.FindStringSubmatch(r.stdout)
	if m == nil || m[1] != "freed" || m[2] != "2" || m[3] != "1" {
		t.Fatalf("final line: want `freed <size>: 2 run directories, 1 gate results`:\n%s", r.stdout)
	}
}

func TestGCDeletesGateResultsOlderThanRetention(t *testing.T) {
	t.Parallel()
	root, s, clock := gcRepo(t)
	gcSeedMixed(t, root, s, clock)
	r := gcRun(t, root)
	if m := gcFinalLine.FindStringSubmatch(r.stdout); r.code != ExitOK || m == nil || m[3] != "1" {
		t.Fatalf("gc: want 1 gate result in the final line: %+v", r)
	}
	ctx := context.Background()
	if _, ok, err := s.PassedGate(ctx, "tree-old", "fp"); err != nil || ok {
		t.Errorf("old gate result still stored (ok=%v, err=%v)", ok, err)
	}
	if _, ok, err := s.PassedGate(ctx, "tree-new", "fp"); err != nil || !ok {
		t.Errorf("new gate result deleted (ok=%v, err=%v)", ok, err)
	}
}

func TestGCDryRunRemovesNothingAndReportsWhatTheRunRemoves(t *testing.T) {
	t.Parallel()
	root, s, clock := gcRepo(t)
	gcSeedMixed(t, root, s, clock)
	runs := project.PathsAt(root).Runs
	files := func() []string {
		var out []string
		filepath.WalkDir(runs, func(p string, _ os.DirEntry, err error) error {
			if err != nil {
				t.Fatal(err)
			}
			out = append(out, p)
			return nil
		})
		return out
	}
	before, rows := files(), gcGateRows(t, s)

	plain := gcRun(t, root, "--dry-run")
	if m := gcFinalLine.FindStringSubmatch(plain.stdout); plain.code != ExitOK || m == nil || m[1] != "would free" {
		t.Fatalf("gc --dry-run: %+v", plain)
	}
	dry := gcRun(t, root, "--dry-run", "--json")
	if dry.code != ExitOK {
		t.Fatalf("gc --dry-run --json: %+v", dry)
	}
	if after := files(); strings.Join(after, "\n") != strings.Join(before, "\n") {
		t.Fatalf("dry run changed .mill/runs:\nbefore %v\nafter  %v", before, after)
	}
	if n := gcGateRows(t, s); n != rows {
		t.Fatalf("dry run changed gate_results: %d rows, want %d", n, rows)
	}

	real := gcRun(t, root, "--json")
	if real.code != ExitOK {
		t.Fatalf("gc --json: %+v", real)
	}
	var d, w gcDoc
	if err := json.Unmarshal([]byte(dry.stdout), &d); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(real.stdout), &w); err != nil {
		t.Fatal(err)
	}
	if !d.DryRun || w.DryRun || d.Schema != schemaGC || d.OlderThan != (14*24*time.Hour).String() {
		t.Errorf("documents: dry %+v, real %+v", d, w)
	}
	if len(d.Removed) == 0 || d.BytesFreed != w.BytesFreed || d.GateResultsDeleted != w.GateResultsDeleted {
		t.Errorf("dry run reports %+v, the run %+v", d, w)
	}
	if dp, wp := gcPaths(d), gcPaths(w); dp != wp {
		t.Errorf("dry run paths %s, run paths %s", dp, wp)
	}
	for _, rm := range w.Removed {
		if gcExists(t, filepath.Join(root, rm.Path)) {
			t.Errorf("%s survived the real run", rm.Path)
		}
	}
}

func gcPaths(d gcDoc) string {
	var out []string
	for _, r := range d.Removed {
		out = append(out, r.Path+"="+strconv.FormatInt(r.Bytes, 10))
	}
	return strings.Join(out, ",")
}

func TestGCKeepsLandedTaskHeldByLiveClaim(t *testing.T) {
	t.Parallel()
	root, s, clock := gcRepo(t)
	g := gcGoal(t, s, "held")
	id := g + "/held"
	gcStatus(t, s, clock, gcT0, id, store.TaskLanded)
	sleeper, _ := startSleeper(t)
	pid := sleeper.Process.Pid
	if err := s.ClaimTasks(context.Background(), store.Claimer{Owner: "keep-" + strconv.Itoa(pid), PID: pid, Command: rcvSleepSeconds, Executable: "sleep"}, []string{id}); err != nil {
		t.Fatal(err)
	}
	dir := gcLog(t, root, id, 100)

	r := gcRun(t, root)
	if m := gcFinalLine.FindStringSubmatch(r.stdout); r.code != ExitOK || m == nil || m[2] != "0" {
		t.Fatalf("gc: want 0 run directories: %+v", r)
	}
	if !gcExists(t, dir) {
		t.Error("gc removed the run directory of a task a live claim holds")
	}
}

func TestGCKeepsGoalOfRunningScopedRun(t *testing.T) {
	root, s, clock := gcRepo(t)
	g := gcGoal(t, s, "a")
	gcStatus(t, s, clock, gcT0, g+"/a", store.TaskLanded)
	dir := gcLog(t, root, g+"/a", 100)
	lock, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, runlock.Scope{Goal: g})
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	if r := gcRun(t, root); r.code != ExitOK || !gcExists(t, dir) {
		t.Fatalf("gc removed the directory of the goal a run covers: %+v", r)
	}
}

func TestGCDoesNotFollowSymlinkOutOfRuns(t *testing.T) {
	t.Parallel()
	root, s, clock := gcRepo(t)
	ctx := context.Background()
	outside := t.TempDir()
	target := filepath.Join(outside, "keep.txt")
	if err := os.WriteFile(target, []byte("precious"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"solo", "linked"} {
		if err := s.CreateTask(ctx, taskspec.Spec{ID: id, Title: id, Kind: "implement", Spec: "s", Size: "S"}); err != nil {
			t.Fatal(err)
		}
		gcStatus(t, s, clock, gcT0, id, store.TaskLanded)
	}
	runs := project.PathsAt(root).Runs
	// A link inside a removable run directory, and a run directory that is itself a link.
	solo := gcLog(t, root, "solo", 10)
	if err := os.Symlink(outside, filepath.Join(solo, "a1", "out")); err != nil {
		t.Fatal(err)
	}
	linked := filepath.Join(runs, "linked")
	if err := os.Symlink(outside, linked); err != nil {
		t.Fatal(err)
	}

	r := gcRun(t, root)
	if r.code != ExitOK {
		t.Fatalf("gc: %+v", r)
	}
	if b, err := os.ReadFile(target); err != nil || string(b) != "precious" {
		t.Fatalf("symlink target damaged: %q, %v", b, err)
	}
	if gcExists(t, solo) {
		t.Error("the run directory holding a link survived")
	}
	if !gcExists(t, linked) || !strings.Contains(r.stderr, "symlink") {
		t.Errorf("gc did not skip the symlinked run directory: %+v", r)
	}
}

func TestGCRemovesSettledGoalPlanAndOldCombinedDirs(t *testing.T) {
	t.Parallel()
	root, s, clock := gcRepo(t)
	runs := project.PathsAt(root).Runs
	ctx := context.Background()
	// The plan directory is made a minute before the goal; an older failed planning run is
	// not tied to any goal and stays.
	failed := filepath.Join(runs, "plans", gcT0.Add(-time.Hour).Format(gcPlanLayout))
	tied := filepath.Join(runs, "plans", gcT0.Add(-time.Minute).Format(gcPlanLayout))
	for _, d := range []string{failed, tied} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	g := gcGoal(t, s, "a")
	gcStatus(t, s, clock, gcT0, g+"/a", store.TaskLanded)
	if err := s.SetGoalStatus(ctx, g, store.GoalLanded, ""); err != nil {
		t.Fatal(err)
	}
	gcLog(t, root, g+"/a", 100)
	old := filepath.Join(runs, "combined", "combined-1")
	latest := filepath.Join(runs, "combined", "combined-2")
	for _, d := range []string{old, latest} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(d, gcT0, gcT0); err != nil {
			t.Fatal(err)
		}
	}

	if err := os.WriteFile(filepath.Join(old, "check.log"), make([]byte, 30), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(old, gcT0, gcT0); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tied, "plan.log"), make([]byte, 7), 0o644); err != nil {
		t.Fatal(err)
	}

	r := gcRun(t, root, "--json")
	if r.code != ExitOK {
		t.Fatalf("gc: %+v", r)
	}
	var d gcDoc
	if err := json.Unmarshal([]byte(r.stdout), &d); err != nil {
		t.Fatal(err)
	}
	// The goal directory is listed once, whole, without its task directory inside it, and
	// bytes_freed is the real byte total: 100 (task log) + 7 (plan) + 30 (combined).
	want := strings.Join([]string{
		filepath.Join(".mill", "runs", g) + "=100",
		filepath.Join(".mill", "runs", "plans", filepath.Base(tied)) + "=7",
		filepath.Join(".mill", "runs", "combined", "combined-1") + "=30",
	}, ",")
	if got := gcPaths(d); got != want {
		t.Errorf("removed %s, want %s", got, want)
	}
	if d.BytesFreed != 137 {
		t.Errorf("bytes_freed %d, want 137", d.BytesFreed)
	}
	for _, gone := range []string{filepath.Join(runs, g), tied, old} {
		if gcExists(t, gone) {
			t.Errorf("%s survived gc:\n%s", gone, r.stdout)
		}
	}
	for _, kept := range []string{failed, latest} {
		if !gcExists(t, kept) {
			t.Errorf("gc removed %s", kept)
		}
	}
}

func TestGCOlderThanOverridesRetention(t *testing.T) {
	t.Parallel()
	root, s, clock := gcRepo(t)
	if err := s.CreateTask(context.Background(), taskspec.Spec{ID: "recent", Title: "r", Kind: "implement", Spec: "s", Size: "S"}); err != nil {
		t.Fatal(err)
	}
	gcStatus(t, s, clock, gcNow.Add(-6*24*time.Hour), "recent", store.TaskLanded)
	dir := gcLog(t, root, "recent", 100)

	if r := gcRun(t, root); r.code != ExitOK || !gcExists(t, dir) {
		t.Fatalf("default retention removed a task landed 6 days ago: %+v", r)
	}
	if r := gcRun(t, root, "--older-than", "bogus"); r.code != ExitUsage || !strings.Contains(r.stderr, "--older-than") {
		t.Fatalf("bad --older-than: %+v", r)
	}
	if r := gcRun(t, root, "--older-than", "120h", "--dry-run"); r.code != ExitOK || !strings.Contains(r.stdout, "would remove") {
		t.Fatalf("--older-than 120h: %+v", r)
	}
	r := gcRun(t, root, "--older-than", "5d", "--json")
	var d gcDoc
	if err := json.Unmarshal([]byte(r.stdout), &d); r.code != ExitOK || err != nil {
		t.Fatalf("--older-than 5d: %+v %v", r, err)
	}
	if d.OlderThan != (5*24*time.Hour).String() || len(d.Removed) != 1 || gcExists(t, dir) {
		t.Errorf("--older-than 5d did not remove the task: %+v", d)
	}
}

func TestGCListedInHelp(t *testing.T) {
	t.Parallel()
	r := run(t, t.TempDir(), nil, "help")
	if !strings.Contains(r.stdout+r.stderr, "remove old run logs and gate results (--dry-run, --json)") {
		t.Fatalf("help does not list gc:\n%s%s", r.stdout, r.stderr)
	}
}
