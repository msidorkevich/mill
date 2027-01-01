package hook_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/pipeline"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/skiptest"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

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

type env struct {
	opts publish.Options
	bare string
}

// hookTmpl is the repository stack starts from: work repository root on main with one
// commit, pushed to the bare remote.git that is its origin.
var hookTmpl = testenv.NewRepoTemplate(func(dir string) error {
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

// stack is a repo with a bare remote and goal g1 with verified task a and task b stacked on it.
// a has a gate event, a verdict, an attempt costing $1.25 and a skip recorded under the old
// event kind; b has a verdict and no gate event (only its recorded gate sha).
func stack(t *testing.T) env {
	t.Helper()
	ctx := context.Background()
	repos := hookTmpl.Copy(t)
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
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "stack", Tasks: []taskspec.Spec{
		{ID: "a", Title: "Task a", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "b", Title: "Task b", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: []string{"a"}},
	}}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "stack", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	aWT, bWT := filepath.Join(t.TempDir(), "a"), filepath.Join(t.TempDir(), "b")
	git(t, root, "worktree", "add", "-q", "-b", "mill/g1/a", aWT, base)
	aHead := writeCommit(t, aWT, "a.txt", "work on a")
	git(t, root, "worktree", "add", "-q", "-b", "mill/g1/b", bWT, aHead)
	bHead := writeCommit(t, bWT, "b.txt", "work on b")
	for _, br := range []store.Branch{
		{TaskID: "g1/a", Name: "mill/g1/a", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: aHead, GateSHA: aHead, Worktree: aWT},
		{TaskID: "g1/b", Name: "mill/g1/b", Base: "mill/g1/a", BaseSHA: aHead, StartSHA: aHead, HeadSHA: bHead, GateSHA: bHead, Worktree: bWT},
	} {
		if err := s.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
		if _, err := s.AppendEvent(ctx, "task-verdict", "", br.TaskID, map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine " + br.TaskID}}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, br.TaskID, store.TaskVerified)
	}
	if _, err := s.AppendEvent(ctx, "task-gate", "", "g1/a", map[string]any{"attempt": 1, "head": aHead, "result": gate.Result{Passed: true}}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, pipeline.OldSkippedTestsEvent, "", "g1/a", map[string]any{"attempt": 1, "head": aHead,
		"skips": []skiptest.Skip{{File: "a_test.go", Line: 3, Reason: "flaky"}}}); err != nil {
		t.Fatal(err)
	}
	id, err := s.StartAttempt(ctx, "g1/a", 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, id, "done", budget.Usage{CostUSD: 1.25}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	cfg := config.Default()
	cfg.PublishStacked = true // these tests publish children stacked on their parents' reviews
	cfg.CheckCmd = "true"
	return env{opts: publish.Options{Store: s, Cfg: cfg, Paths: paths}, bare: bare}
}

func (e env) publish(t *testing.T, id string) publish.Result {
	t.Helper()
	o := e.opts
	o.TaskID = id
	res, err := publish.Publish(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func (e env) build(t *testing.T, id, event, previousBase string) (hook.Document, map[string]any) {
	t.Helper()
	d, err := hook.Build(context.Background(), e.opts.Store, e.opts.Cfg, e.opts.Paths.Root, id, event, previousBase)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return d, m
}

func TestBuildDocumentForBottomTaskHasEveryField(t *testing.T) {
	t.Parallel()
	e := stack(t)
	res := e.publish(t, "g1/a")
	d, m := e.build(t, "g1/a", hook.EventPublish, "")

	body, _, _ := strings.Cut(git(t, e.bare, "log", "-1", "--format=%b", res.SHA), "\n\nMill-Task:")
	aBr, err := e.opts.Store.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	want := hook.Document{
		Schema: "mill/hook@1", Event: "publish", GoalID: "g1", TaskID: "g1/a", Title: "Task a", Description: body,
		ReviewBranch: "review/g1/a", BaseBranch: "main", HeadSHA: res.SHA, Remote: "origin", RemoteURL: e.bare,
		StackPosition: 1, Verifier: hook.Verifier{Verdict: "pass", Summary: "fine g1/a"},
		Gate: hook.Gate{Passed: true, SHA: aBr.HeadSHA}, CostUSD: 1.25,
		SkippedTests: []skiptest.Skip{{File: "a_test.go", Line: 3, Reason: "flaky"}},
		MergeFirst:   []hook.MergeFirst{},
	}
	if !reflect.DeepEqual(d, want) {
		t.Errorf("document =\n%+v\nwant\n%+v", d, want)
	}
	if strings.Contains(d.Description, "Mill-") || strings.HasPrefix(d.Description, "Task a") || !strings.HasPrefix(d.Description, "Task: g1/a\n") {
		t.Errorf("description is not the commit body without subject and trailers:\n%s", d.Description)
	}
	for _, k := range []string{"schema", "event", "goal_id", "task_id", "title", "description", "review_branch", "base_branch",
		"head_sha", "remote", "remote_url", "stack_position", "verifier", "gate", "cost_usd", "skipped_tests"} {
		if _, ok := m[k]; !ok {
			t.Errorf("JSON lacks %q: %v", k, m)
		}
	}
	for _, k := range []string{"previous_base", "parent_task_id", "parent_review_branch"} {
		if _, ok := m[k]; ok {
			t.Errorf("JSON of a bottom task with no previous base has %q", k)
		}
	}
}

func TestBuildDocumentForStackedChildNamesItsParent(t *testing.T) {
	t.Parallel()
	e := stack(t)
	e.publish(t, "g1/a")
	res := e.publish(t, "g1/b")
	d, m := e.build(t, "g1/b", hook.EventUpdate, "main")

	if d.ParentTaskID != "g1/a" || d.ParentReviewBranch != "review/g1/a" || d.StackPosition != 2 || d.BaseBranch != "review/g1/a" {
		t.Errorf("stack fields: parent %q %q, position %d, base %q", d.ParentTaskID, d.ParentReviewBranch, d.StackPosition, d.BaseBranch)
	}
	if d.Event != "update" || d.ReviewBranch != "review/g1/b" || d.HeadSHA != res.SHA || d.Schema != "mill/hook@1" {
		t.Errorf("document = %+v", d)
	}
	if body, _, _ := strings.Cut(git(t, e.bare, "log", "-1", "--format=%b", res.SHA), "\n\nMill-Task:"); d.Description != body {
		t.Errorf("description = %q, want the commit body without trailers %q", d.Description, body)
	}
	bBr, _ := e.opts.Store.GetBranch(context.Background(), "g1/b")
	if d.Gate != (hook.Gate{Passed: true, SHA: bBr.HeadSHA}) || d.CostUSD != 0 || d.SkippedTests == nil || len(d.SkippedTests) != 0 {
		t.Errorf("gate %+v, cost %v, skips %#v", d.Gate, d.CostUSD, d.SkippedTests)
	}
	if m["previous_base"] != "main" || m["parent_task_id"] != "g1/a" || m["stack_position"] != float64(2) {
		t.Errorf("JSON = %v", m)
	}
}

func TestBuildRefusesUnpublishedTask(t *testing.T) {
	t.Parallel()
	e := stack(t)
	_, err := hook.Build(context.Background(), e.opts.Store, e.opts.Cfg, e.opts.Paths.Root, "g1/b", hook.EventPublish, "")
	if err == nil {
		t.Fatal("Build of an unpublished task succeeded")
	}
	if msg := err.Error(); !strings.Contains(msg, "g1/b") || !strings.Contains(msg, "not published") || !strings.Contains(msg, "mill review approve g1/b") {
		t.Errorf("error = %v", err)
	}
}

func TestStatusBuildDocumentHasStatusEventAndPublishedCommit(t *testing.T) {
	t.Parallel()
	e := stack(t)
	res := e.publish(t, "g1/a")
	d, m := e.build(t, "g1/a", hook.EventStatus, "")
	if d.Event != "status" || m["event"] != "status" || d.Schema != "mill/hook@1" {
		t.Errorf("event %q (JSON %v), schema %q; want status, mill/hook@1", d.Event, m["event"], d.Schema)
	}
	if d.HeadSHA != res.SHA || m["head_sha"] != res.SHA {
		t.Errorf("head_sha = %q, want the published commit %q", d.HeadSHA, res.SHA)
	}
}

// mfFanIn adds goal g2 to e's store: published tasks p1 and p2, pending p3, and q, which
// depends on all three (in that plan order) and is published at the base commit. p1 has a
// published ref and a GitHub PR URL from its publish hook (a later failed update hook
// printed another URL); p2 has no published ref and a Bitbucket PR URL from its update hook.
func mfFanIn(t *testing.T, e env) {
	t.Helper()
	ctx := context.Background()
	s := e.opts.Store
	pl := plan.Plan{Goal: "fan-in", Tasks: []taskspec.Spec{
		{ID: "p1", Title: "P1", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "p2", Title: "P2", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "p3", Title: "P3", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S"},
		{ID: "q", Title: "Q", Kind: "implement", Spec: "write", Acceptance: []string{"ok"}, Owns: []string{}, Size: "S", DependsOn: []string{"p1", "p2", "p3"}},
	}}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "fan-in", raw)
	if err != nil {
		t.Fatal(err)
	}
	if g.ID != "g2" {
		t.Fatalf("goal id = %q, want g2", g.ID)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	base := git(t, e.opts.Paths.Root, "rev-parse", "main")
	for _, br := range []store.Branch{
		{TaskID: "g2/p1", Name: "mill/g2/p1", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: base, PublishedRef: "review/custom/p1", PublishedSHA: base},
		{TaskID: "g2/p2", Name: "mill/g2/p2", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: base},
		{TaskID: "g2/p3", Name: "mill/g2/p3", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: base},
		{TaskID: "g2/q", Name: "mill/g2/q", Base: "main", BaseSHA: base, StartSHA: base, HeadSHA: base, PublishedRef: "review/g2/q", PublishedSHA: base},
	} {
		if err := s.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
	}
	for _, ev := range []struct {
		task  string
		event string
		exit  int
		tail  string
	}{
		{"g2/p1", hook.EventPublish, 0, "created https://github.com/o/r/pull/41."},
		{"g2/p1", hook.EventUpdate, 1, "failed: https://github.com/o/r/pull/99"},
		{"g2/p2", hook.EventUpdate, 0, "see https://bitbucket.org/o/r/pull-requests/7/overview"},
		{"g2/p3", hook.EventPublish, 0, "https://github.com/o/r/pull/3"},
	} {
		if err := s.RecordHookRun(ctx, "g2", ev.task, store.HookRunData{Event: ev.event, ExitCode: ev.exit, OutputTail: ev.tail}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := s.AppendEvent(ctx, "task-verdict", "", "g2/q", map[string]any{"verdict": prompt.VerifierOutput{Verdict: "pass", Summary: "fine"}}); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"g2/p1", "g2/p2", "g2/q"} {
		storetest.SetStatus(t, s, id, store.TaskPublished)
	}
}

func TestBuildMergeFirstListsPublishedParentsWithPRNumbers(t *testing.T) {
	t.Parallel()
	e := stack(t)
	mfFanIn(t, e)
	d, m := e.build(t, "g2/q", hook.EventUpdate, "")

	want := []hook.MergeFirst{
		{TaskID: "g2/p1", ReviewBranch: "review/custom/p1", PRURL: "https://github.com/o/r/pull/41", PRNumber: 41},
		{TaskID: "g2/p2", ReviewBranch: "review/g2/p2", PRURL: "https://bitbucket.org/o/r/pull-requests/7/overview", PRNumber: 7},
	}
	if !reflect.DeepEqual(d.MergeFirst, want) {
		t.Errorf("merge_first =\n%+v\nwant\n%+v", d.MergeFirst, want)
	}
	items, ok := m["merge_first"].([]any)
	if !ok || len(items) != 2 {
		t.Fatalf("JSON merge_first = %#v", m["merge_first"])
	}
	first := items[0].(map[string]any)
	wantJSON := map[string]any{"task_id": "g2/p1", "review_branch": "review/custom/p1",
		"pr_url": "https://github.com/o/r/pull/41", "pr_number": float64(41), "landed": false}
	if !reflect.DeepEqual(first, wantJSON) {
		t.Errorf("JSON merge_first[0] = %v, want %v", first, wantJSON)
	}
}

func TestBuildMergeFirstMarksLandedParent(t *testing.T) {
	t.Parallel()
	e := stack(t)
	mfFanIn(t, e)
	storetest.SetStatus(t, e.opts.Store, "g2/p1", store.TaskLanded)
	d, m := e.build(t, "g2/q", hook.EventUpdate, "")

	if len(d.MergeFirst) != 2 {
		t.Fatalf("merge_first = %+v, want p1 and p2", d.MergeFirst)
	}
	want := hook.MergeFirst{TaskID: "g2/p1", ReviewBranch: "review/custom/p1", PRURL: "https://github.com/o/r/pull/41", PRNumber: 41, Landed: true}
	if d.MergeFirst[0] != want {
		t.Errorf("merge_first[0] = %+v, want %+v", d.MergeFirst[0], want)
	}
	if d.MergeFirst[1].TaskID != "g2/p2" || d.MergeFirst[1].Landed {
		t.Errorf("merge_first[1] = %+v, want unlanded g2/p2", d.MergeFirst[1])
	}
	if got := m["merge_first"].([]any)[0].(map[string]any)["landed"]; got != true {
		t.Errorf("JSON merge_first[0].landed = %v, want true", got)
	}
}

func TestBuildMergeFirstEmptyWithoutParents(t *testing.T) {
	t.Parallel()
	e := stack(t)
	e.publish(t, "g1/a")
	d, m := e.build(t, "g1/a", hook.EventPublish, "")
	if d.MergeFirst == nil || len(d.MergeFirst) != 0 {
		t.Errorf("merge_first = %#v, want an empty non-nil list", d.MergeFirst)
	}
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"merge_first":[]`) {
		t.Errorf("JSON lacks \"merge_first\":[]: %s", raw)
	}
	if items, ok := m["merge_first"].([]any); !ok || len(items) != 0 {
		t.Errorf("JSON merge_first = %#v, want []", m["merge_first"])
	}
}

func eventJSON(t *testing.T, d hook.Document) map[string]any {
	t.Helper()
	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestEventDocumentForBlockedTaskCarriesStatusAndReason(t *testing.T) {
	t.Parallel()
	e := stack(t)
	ctx := context.Background()
	storetest.SetStatus(t, e.opts.Store, "g1/b", store.TaskRunning)
	if err := e.opts.Store.SetTaskStatus(ctx, "g1/b", store.TaskBlocked, "", "gate failed: make check"); err != nil {
		t.Fatal(err)
	}
	d, err := hook.EventDocument(ctx, e.opts.Store, e.opts.Cfg, hook.EventBlocked, "g1", "g1/b", nil)
	if err != nil {
		t.Fatal(err)
	}
	bBr, err := e.opts.Store.GetBranch(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if d.Schema != hook.Schema || d.Event != "blocked" || d.GoalID != "g1" || d.TaskID != "g1/b" || d.Title != "Task b" {
		t.Errorf("document identity = %+v", d)
	}
	if d.Status != store.TaskBlocked || d.Reason != "gate failed: make check" {
		t.Errorf("status, reason = %q, %q", d.Status, d.Reason)
	}
	if d.HeadSHA != bBr.HeadSHA || d.ReviewBranch != "" || d.Verifier.Verdict != "pass" || d.Item != nil {
		t.Errorf("unpublished task document = %+v", d)
	}
	m := eventJSON(t, d)
	if m["status"] != "blocked" || m["reason"] != "gate failed: make check" {
		t.Errorf("JSON status, reason = %v, %v", m["status"], m["reason"])
	}
	if _, ok := m["item"]; ok {
		t.Errorf("a status document has an item: %v", m)
	}
}

func TestEventDocumentForPublishedTaskNamesItsReviewBranch(t *testing.T) {
	t.Parallel()
	e := stack(t)
	res := e.publish(t, "g1/a")
	d, err := hook.EventDocument(context.Background(), e.opts.Store, e.opts.Cfg, hook.EventVerified, "", "g1/a", nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.GoalID != "g1" || d.Status != store.TaskPublished || d.ReviewBranch != "review/g1/a" || d.HeadSHA != res.SHA || d.CostUSD != 1.25 {
		t.Errorf("document = %+v", d)
	}
}

func TestEventDocumentForGoalNeedsYouItemHasNoTask(t *testing.T) {
	t.Parallel()
	e := stack(t)
	item := &hook.Item{Kind: "plan", Text: "plan of g1 awaits approval", Command: "mill plan approve g1", Key: "plan:g1",
		PRURL: "https://forge.example.test/acme/widgets/pull/7"}
	d, err := hook.EventDocument(context.Background(), e.opts.Store, e.opts.Cfg, hook.EventNeedsYou, "g1", "", item)
	if err != nil {
		t.Fatal(err)
	}
	m := eventJSON(t, d)
	if m["task_id"] != "" || m["goal_id"] != "g1" || m["event"] != "needs_you" {
		t.Errorf("task_id, goal_id, event = %v, %v, %v", m["task_id"], m["goal_id"], m["event"])
	}
	want := map[string]any{"kind": "plan", "text": "plan of g1 awaits approval", "command": "mill plan approve g1", "key": "plan:g1",
		"pr_url": "https://forge.example.test/acme/widgets/pull/7"}
	if !reflect.DeepEqual(m["item"], want) {
		t.Errorf("item = %v, want %v", m["item"], want)
	}
	if _, ok := m["status"]; ok {
		t.Errorf("a goal item document has a status: %v", m)
	}

	item.PRURL = ""
	d, err = hook.EventDocument(context.Background(), e.opts.Store, e.opts.Cfg, hook.EventNeedsYou, "g1", "", item)
	if err != nil {
		t.Fatal(err)
	}
	if got := eventJSON(t, d)["item"].(map[string]any); len(got) != 4 || got["pr_url"] != nil {
		t.Errorf("item without a PR = %v, want kind, text, command and key only", got)
	}
}

func TestEventDocumentRefusesMismatchedInput(t *testing.T) {
	t.Parallel()
	e := stack(t)
	ctx := context.Background()
	item := &hook.Item{Kind: "plan", Text: "t", Command: "c", Key: "k"}
	for _, c := range []struct {
		event, goal, task string
		item              *hook.Item
	}{
		{hook.EventPublish, "g1", "g1/a", nil},
		{hook.EventNeedsYou, "g1", "", nil},
		{hook.EventBlocked, "g1", "g1/a", item},
		{hook.EventBlocked, "g1", "", nil},
		{hook.EventNeedsYou, "g9", "", item},
	} {
		if _, err := hook.EventDocument(ctx, e.opts.Store, e.opts.Cfg, c.event, c.goal, c.task, c.item); err == nil {
			t.Errorf("EventDocument(%s, %q, %q, item %v) succeeded, want an error", c.event, c.goal, c.task, c.item != nil)
		}
	}
}

func TestBuildDocumentCarriesRepoBaseBranchOnlyWhenItDiffers(t *testing.T) {
	t.Parallel()
	e := stack(t)
	e.publish(t, "g1/a")
	e.publish(t, "g1/b")

	d, m := e.build(t, "g1/b", hook.EventUpdate, "")
	if d.BaseBranch != "review/g1/a" || m["repo_base_branch"] != "main" {
		t.Errorf("stacked task: base_branch %q, repo_base_branch %v, want review/g1/a and main", d.BaseBranch, m["repo_base_branch"])
	}
	d, m = e.build(t, "g1/a", hook.EventUpdate, "")
	if v, ok := m["repo_base_branch"]; d.BaseBranch != "main" || ok {
		t.Errorf("bottom task: base_branch %q, repo_base_branch %v, want main and none", d.BaseBranch, v)
	}
}
