package mergewatch

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/syncer"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}

var checkTime = time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := gitx.Run(context.Background(), dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func writeCommit(t *testing.T, dir, name, msg string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(name+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, dir, "add", name)
	git(t, dir, "commit", "-q", "-m", msg)
	return git(t, dir, "rev-parse", "HEAD")
}

// mergewatchTmpl is the repository fixture starts from: work repository root on main with one
// commit, pushed to the bare remote.git that is its origin.
var mergewatchTmpl = testenv.NewRepoTemplate(func(dir string) error {
	root, bare := filepath.Join(dir, "root"), filepath.Join(dir, "remote.git")
	if err := os.Mkdir(root, 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(root, "README"), []byte("README\n"), 0o644); err != nil {
		return err
	}
	for _, args := range [][]string{
		{"init", "-q", "-b", "main"},
		{"add", "README"},
		{"commit", "-q", "-m", "init"},
		{"init", "-q", "--bare", bare},
		{"remote", "add", "origin", bare},
		{"push", "-q", "origin", "main"},
	} {
		if _, err := gitx.Run(context.Background(), root,
			append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...); err != nil {
			return err
		}
	}
	return nil
})

// fixture is a repo with a bare remote and one published task per id: its branch mill/t/<id>
// adds <id>.txt off main and is pushed to the remote branch review/<id>. Every claim counts as
// alive, so a claim another claimer holds makes the task busy.
func fixture(t *testing.T, ids ...string) (Options, string) {
	t.Helper()
	ctx := context.Background()
	repos := mergewatchTmpl.Copy(t)
	root := filepath.Join(t.TempDir(), "root") // unresolved, as t.TempDir returns it
	if err := os.Rename(filepath.Join(repos, "root"), root); err != nil {
		t.Fatal(err)
	}
	base := git(t, root, "rev-parse", "HEAD")
	bare := filepath.Join(repos, "remote.git")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.MillDir, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) },
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, id := range ids {
		spec := taskspec.Spec{ID: id, Title: "Task " + id, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Size: "S"}
		if err := s.CreateTask(ctx, spec); err != nil {
			t.Fatal(err)
		}
		publishTask(t, s, root, base, id)
	}
	cfg := config.Default()
	cfg.CheckCmd = "true"
	return Options{Store: s, Cfg: cfg, Paths: paths, Claimer: store.NewClaimer("mergewatch"), Now: func() time.Time { return checkTime }}, bare
}

// publishTask gives the stored task id its branch off base, pushed to review/<id>, and marks it
// published.
func publishTask(t *testing.T, s *store.Store, root, base, id string) {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt")
	name := "mill/t/" + id
	git(t, root, "worktree", "add", "-q", "-b", name, wt, base)
	head := writeCommit(t, wt, strings.ReplaceAll(id, "/", "-")+".txt", "work on "+id)
	git(t, root, "push", "-q", "origin", name+":refs/heads/review/"+id)
	br := store.Branch{TaskID: id, Name: name, Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: head, GateSHA: head, Worktree: wt,
		PublishedSHA: head, PublishedRef: "review/" + id}
	if err := s.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, id, store.TaskPublished)
}

// goalFixture is fixture with one approved goal that has a task per name, none of them started.
// It returns the goal's id; the task ids are <goal>/<name>.
func goalFixture(t *testing.T, names ...string) (Options, string, string) {
	t.Helper()
	ctx := context.Background()
	o, bare := fixture(t)
	g, err := o.Store.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	p := plan.Plan{Goal: "goal"}
	for _, n := range names {
		p.Tasks = append(p.Tasks, taskspec.Spec{ID: n, Title: "Task " + n, Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Size: "S"})
	}
	if err := o.Store.ApproveGoal(ctx, g.ID, p); err != nil {
		t.Fatal(err)
	}
	return o, bare, g.ID
}

func goalStatus(t *testing.T, o Options, id string) string {
	t.Helper()
	g, err := o.Store.GetGoal(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return g.Status
}

// goalLandedEvents counts the goal-status events that record goal as landed.
func goalLandedEvents(t *testing.T, o Options, goal string) int {
	t.Helper()
	evs, err := o.Store.Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.Kind != "goal-status" || e.GoalID != goal {
			continue
		}
		var d store.GoalStatusData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		if d.Status == store.GoalLanded {
			n++
		}
	}
	return n
}

// mergeOnForge merges the remote branch review/<id> into the remote main.
func mergeOnForge(t *testing.T, bare, id string) {
	t.Helper()
	forge := filepath.Join(t.TempDir(), "forge")
	git(t, t.TempDir(), "clone", "-q", bare, forge)
	git(t, forge, "checkout", "-q", "-B", "main", "origin/main")
	git(t, forge, "merge", "-q", "--no-ff", "-m", "Merge "+id, "origin/review/"+id)
	git(t, forge, "push", "-q", "origin", "main")
}

func status(t *testing.T, o Options, id string) string {
	t.Helper()
	tk, err := o.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

func lastCheck(t *testing.T, o Options) (time.Time, bool) {
	t.Helper()
	at, ok, err := o.Store.LastMergeCheck(context.Background(), o.Paths.Root)
	if err != nil {
		t.Fatal(err)
	}
	return at, ok
}

// writeHook writes an executable status hook and returns the command that runs it.
func writeHook(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "hook.sh")
	testenv.WriteExecutable(t, p, []byte("#!/bin/sh\n"+body))
	return testenv.Quote(p)
}

func TestCheckLandsPublishedTaskMergedOnTheRemoteAndRecordsTheCheck(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t, "merged", "open")
	mergeOnForge(t, bare, "merged")

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	want := Result{Landed: []Landed{{TaskID: "merged", Method: syncer.MethodAncestor}}, Busy: []syncer.Busy{}, GoalsLanded: []string{}}
	if !reflect.DeepEqual(res, want) {
		t.Errorf("result = %+v, want %+v", res, want)
	}
	if got := status(t, o, "merged"); got != store.TaskLanded {
		t.Errorf("merged status = %s", got)
	}
	if got := status(t, o, "open"); got != store.TaskPublished {
		t.Errorf("open status = %s", got)
	}
	if at, ok := lastCheck(t, o); !ok || !at.Equal(checkTime) {
		t.Errorf("last merge check = %v %v, want %v", at, ok, checkTime)
	}
	// The claim was released.
	if err := o.Store.ClaimTasks(context.Background(), store.NewClaimer("other"), []string{"merged"}); err != nil {
		t.Errorf("claim not released: %v", err)
	}
}

func TestMergeCheckLandsGoalWhenItLandsTheLastTask(t *testing.T) {
	t.Parallel()
	o, bare, g := goalFixture(t, "done", "gone", "last")
	root := o.Paths.Root
	storetest.SetStatus(t, o.Store, g+"/done", store.TaskLanded)
	storetest.SetStatus(t, o.Store, g+"/gone", store.TaskDropped)
	publishTask(t, o.Store, root, git(t, root, "rev-parse", "main"), g+"/last")
	mergeOnForge(t, bare, g+"/last")

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(res.GoalsLanded, []string{g}) {
		t.Errorf("goals landed = %v, want [%s]", res.GoalsLanded, g)
	}
	if got := goalStatus(t, o, g); got != store.GoalLanded {
		t.Errorf("goal status = %s, want landed", got)
	}
	if n := goalLandedEvents(t, o, g); n != 1 {
		t.Errorf("goal-status landed events = %d, want 1", n)
	}
}

func TestMergeCheckLeavesGoalOpenWhileATaskIsUnfinished(t *testing.T) {
	t.Parallel()
	o, bare, g := goalFixture(t, "merged", "open")
	root := o.Paths.Root
	base := git(t, root, "rev-parse", "main")
	publishTask(t, o.Store, root, base, g+"/merged")
	publishTask(t, o.Store, root, base, g+"/open")
	mergeOnForge(t, bare, g+"/merged")
	before := goalStatus(t, o, g)

	res, err := Check(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 1 || len(res.GoalsLanded) != 0 {
		t.Errorf("result = %+v, want one task and no goal landed", res)
	}
	if got := goalStatus(t, o, g); got != before {
		t.Errorf("goal status = %s, want %s", got, before)
	}
	if n := goalLandedEvents(t, o, g); n != 0 {
		t.Errorf("goal-status landed events = %d, want none", n)
	}
}

func TestLoopPrintsOneLinePerLandedGoal(t *testing.T) {
	t.Parallel()
	o, bare, g := goalFixture(t, "a", "b")
	root := o.Paths.Root
	base := git(t, root, "rev-parse", "main")
	for _, id := range []string{g + "/a", g + "/b"} {
		publishTask(t, o.Store, root, base, id)
		mergeOnForge(t, bare, id)
	}
	var out bytes.Buffer
	o.Out = &out

	Loop(context.Background(), o, time.Minute, func(context.Context, time.Duration) bool { return false })

	want := g + "/a: merged on the forge; landed\n" + g + "/b: merged on the forge; landed\n" +
		g + ": every task landed; goal landed\n"
	if got := out.String(); got != want {
		t.Errorf("out = %q, want %q", got, want)
	}
}

func TestCheckReportsTaskClaimedElsewhereBusyAndLeavesItPublished(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare := fixture(t, "t")
	mergeOnForge(t, bare, "t")
	other := store.NewClaimer("run")
	if err := o.Store.ClaimTasks(ctx, other, []string{"t"}); err != nil {
		t.Fatal(err)
	}

	res, err := Check(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Landed) != 0 || len(res.Busy) != 1 || res.Busy[0].TaskID != "t" {
		t.Errorf("result = %+v, want t busy and nothing landed", res)
	}
	if got := status(t, o, "t"); got != store.TaskPublished {
		t.Errorf("status = %s", got)
	}
	// Once the other claimer is done, the next check lands it.
	if err := o.Store.ReleaseClaims(ctx, other, []string{"t"}); err != nil {
		t.Fatal(err)
	}
	if res, err := Check(ctx, o); err != nil || len(res.Landed) != 1 {
		t.Fatalf("second check = %+v %v", res, err)
	}
}

func TestCheckFailsWithoutRecordingWhenTheFetchFails(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t, "t")
	if err := os.RemoveAll(bare); err != nil {
		t.Fatal(err)
	}
	if _, err := Check(context.Background(), o); err == nil || !strings.Contains(err.Error(), "fetch origin") {
		t.Fatalf("err = %v, want a fetch failure", err)
	}
	if at, ok := lastCheck(t, o); ok {
		t.Errorf("merge check recorded at %v", at)
	}
}

func TestLoopLandsTaskMergedBetweenTicksOnTheNextTick(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t, "t")
	var out bytes.Buffer
	o.Out = &out
	const interval = 7 * time.Minute
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		if d != interval {
			t.Errorf("wait got %s, want %s", d, interval)
		}
		waits++
		switch waits {
		case 1:
			// The first tick ran and found nothing merged; merge before the next one.
			if got := status(t, o, "t"); got != store.TaskPublished {
				t.Errorf("status after the first tick = %s", got)
			}
			mergeOnForge(t, bare, "t")
			return true
		case 2:
			return true // a third tick has nothing new to land
		}
		return false
	}

	Loop(context.Background(), o, interval, wait)

	if waits != 3 {
		t.Errorf("wait called %d times, want 3", waits)
	}
	if got := status(t, o, "t"); got != store.TaskLanded {
		t.Errorf("status = %s", got)
	}
	if got, want := out.String(), "t: merged on the forge; landed\n"; got != want {
		t.Errorf("out = %q, want %q", got, want)
	}
}

func TestLoopReportsFailedCheckAndKeepsGoing(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t, "t")
	o.Cfg.Remote = "missing"
	var out bytes.Buffer
	o.Out = &out
	ticks := 0
	Loop(context.Background(), o, time.Minute, func(ctx context.Context, d time.Duration) bool {
		ticks++
		return ticks < 2
	})
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("out = %q, want one failure line per tick", out.String())
	}
	for _, l := range lines {
		if !strings.HasPrefix(l, "merge check failed: fetch missing") || !strings.Contains(l, "checking again in 1m0s") {
			t.Errorf("line = %q", l)
		}
	}
}

func TestLoopStopsWhenTheContextEnds(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	waits := 0
	Loop(ctx, o, time.Minute, func(ctx context.Context, d time.Duration) bool {
		waits++
		cancel()
		return true
	})
	if waits != 1 {
		t.Errorf("wait called %d times after the context ended, want 1", waits)
	}
}

func TestRefreshNotesStoresTheListedPRsMergedByNumber(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _ := fixture(t)
	o.Cfg.NeedsBranches = []string{"notes/*", "docs/*"}
	o.Cfg.Status = writeHook(t, `in=$(cat)
case "$in" in
*'"branch_pattern":"notes/*"'*)
  echo '{"schema":"mill/pr-list@1","prs":[{"number":12,"branch":"notes/b","target":"main","url":"u12","title":"B"},{"number":3,"branch":"notes/a","target":"main","url":"u3","title":"A"}]}' ;;
*'"branch_pattern":"docs/*"'*)
  echo '{"schema":"mill/pr-list@1","prs":[{"number":12,"branch":"notes/b","target":"main","url":"u12","title":"B"},{"number":5,"branch":"docs/c","target":"main","url":"u5","title":"C"}]}' ;;
*) exit 3 ;;
esac
`)

	if err := RefreshNotes(ctx, o); err != nil {
		t.Fatal(err)
	}
	prs, at, ok, err := o.Store.NotesPRs(ctx, o.Paths.Root)
	if err != nil || !ok {
		t.Fatalf("notes PRs = %v %v", ok, err)
	}
	want := []store.NotesPR{
		{Number: 3, Branch: "notes/a", URL: "u3", Title: "A"},
		{Number: 5, Branch: "docs/c", URL: "u5", Title: "C"},
		{Number: 12, Branch: "notes/b", URL: "u12", Title: "B"},
	}
	if !reflect.DeepEqual(prs, want) || !at.Equal(checkTime) {
		t.Errorf("notes PRs = %+v at %v, want %+v at %v", prs, at, want, checkTime)
	}
}

func TestRefreshNotesDoesNothingWithoutPatterns(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, _ := fixture(t)
	o.Cfg.NeedsBranches = nil
	o.Cfg.Status = writeHook(t, "exit 1\n")
	if err := RefreshNotes(ctx, o); err != nil {
		t.Fatal(err)
	}
	if _, _, ok, err := o.Store.NotesPRs(ctx, o.Paths.Root); err != nil || ok {
		t.Errorf("notes PRs recorded = %v %v", ok, err)
	}
}

func TestRefreshNotesFailingHookReturnsErrorAndLeavesLandingAlone(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o, bare := fixture(t, "t")
	o.Cfg.NeedsBranches = []string{"notes/*"}
	o.Cfg.Status = writeHook(t, "echo 'forge is down' >&2\nexit 1\n")
	mergeOnForge(t, bare, "t")

	if err := RefreshNotes(ctx, o); err == nil || !strings.Contains(err.Error(), "exit 1") {
		t.Fatalf("err = %v, want the hook failure", err)
	}
	if _, _, ok, err := o.Store.NotesPRs(ctx, o.Paths.Root); err != nil || ok {
		t.Errorf("notes PRs recorded = %v %v", ok, err)
	}

	var out bytes.Buffer
	o.Out = &out
	Loop(ctx, o, time.Minute, func(context.Context, time.Duration) bool { return false })
	if got := status(t, o, "t"); got != store.TaskLanded {
		t.Errorf("status = %s", got)
	}
	if at, ok := lastCheck(t, o); !ok || !at.Equal(checkTime) {
		t.Errorf("last merge check = %v %v", at, ok)
	}
	lines := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(lines) != 2 || lines[0] != "t: merged on the forge; landed" || !strings.HasPrefix(lines[1], "notes PRs not refreshed: ") {
		t.Errorf("out = %q", out.String())
	}
}

func TestCheckReturnsAFailureToRecordTheLandedGoal(t *testing.T) {
	t.Parallel()
	o, bare, g := goalFixture(t, "last")
	root := o.Paths.Root
	publishTask(t, o.Store, root, git(t, root, "rev-parse", "main"), g+"/last")
	mergeOnForge(t, bare, g+"/last")
	if _, err := o.Store.DB().Exec(`CREATE TRIGGER refuse_goal BEFORE UPDATE ON goals BEGIN SELECT RAISE(ABORT, 'refused'); END`); err != nil {
		t.Fatal(err)
	}

	res, err := Check(context.Background(), o)
	if err == nil || !strings.Contains(err.Error(), "every task of goal "+g+" landed or was dropped but recording it failed") {
		t.Fatalf("err = %v, want the goal recording failure", err)
	}
	if len(res.Landed) != 1 || len(res.GoalsLanded) != 0 {
		t.Errorf("result = %+v, want the task landed and no goal", res)
	}
	if at, ok := lastCheck(t, o); ok {
		t.Errorf("merge check recorded at %v", at)
	}
}

func TestLoopCallsAfterCheckAfterEveryCheckWithItsResult(t *testing.T) {
	t.Parallel()
	o, bare := fixture(t, "t")
	mergeOnForge(t, bare, "t")
	var events []string
	o.AfterCheck = func(_ context.Context, res Result) {
		ids := []string{}
		for _, l := range res.Landed {
			ids = append(ids, l.TaskID)
		}
		events = append(events, "after["+strings.Join(ids, ",")+"]:"+string(status(t, o, "t")))
	}
	waits := 0
	Loop(context.Background(), o, time.Minute, func(context.Context, time.Duration) bool {
		events = append(events, "wait")
		waits++
		return waits < 2
	})

	want := []string{"after[t]:" + string(store.TaskLanded), "wait", "after[]:" + string(store.TaskLanded), "wait"}
	if !slices.Equal(events, want) {
		t.Errorf("events = %q, want %q", events, want)
	}
}

func TestLoopCallsAfterCheckAfterAFailedCheck(t *testing.T) {
	t.Parallel()
	o, _ := fixture(t, "t")
	o.Cfg.Remote = "missing"
	var out bytes.Buffer
	o.Out = &out
	calls := 0
	o.AfterCheck = func(context.Context, Result) {
		calls++
		if !strings.Contains(out.String(), "merge check failed:") {
			t.Errorf("AfterCheck ran before the failed check was reported: %q", out.String())
		}
	}
	Loop(context.Background(), o, time.Minute, func(context.Context, time.Duration) bool { return false })
	if calls != 1 {
		t.Errorf("AfterCheck called %d times after one failed check, want 1", calls)
	}
}
