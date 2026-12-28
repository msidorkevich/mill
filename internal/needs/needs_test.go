package needs

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// fixture builds a temporary store for Compute.
type fixture struct {
	t   *testing.T
	ctx context.Context
	s   *store.Store
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	ctx := context.Background()
	fixed := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return fixed }})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { s.Close() })
	return &fixture{t: t, ctx: ctx, s: s}
}

func specs(tasks ...[]string) []taskspec.Spec {
	var out []taskspec.Spec
	for _, tk := range tasks {
		out = append(out, taskspec.Spec{ID: tk[0], Title: "Task " + tk[0], Kind: "implement", Spec: tk[0],
			Acceptance: []string{tk[0]}, Checks: []string{}, Owns: []string{tk[0] + ".txt"},
			DependsOn: append([]string{}, tk[1:]...), Size: "S"})
	}
	return out
}

// goal creates and approves a goal whose tasks are given as "id", "dep", ... (deps optional).
func (f *fixture) goal(tasks ...[]string) string {
	f.t.Helper()
	g, err := f.s.CreateGoal(f.ctx, "goal", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.ApproveGoal(f.ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: specs(tasks...)}); err != nil {
		f.t.Fatal(err)
	}
	return g.ID
}

// draft creates a draft goal titled title; with tasks it carries a plan awaiting approval.
func (f *fixture) draft(title string, tasks ...[]string) string {
	f.t.Helper()
	var raw json.RawMessage
	if len(tasks) > 0 {
		var err error
		raw, err = json.Marshal(plan.Plan{Goal: title, Assumptions: []string{}, Tasks: specs(tasks...)})
		if err != nil {
			f.t.Fatal(err)
		}
	}
	g, err := f.s.CreateGoal(f.ctx, title, raw)
	if err != nil {
		f.t.Fatal(err)
	}
	return g.ID
}

func (f *fixture) status(id, status string) {
	f.t.Helper()
	storetest.SetStatus(f.t, f.s, id, status)
}

// stop runs id and ends the run as status (blocked or failed) with reason.
func (f *fixture) stop(id, status, reason string) {
	f.t.Helper()
	f.status(id, store.TaskRunning)
	if err := f.s.SetTaskStatus(f.ctx, id, status, store.PhaseGate, reason); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) approve(id string) {
	f.t.Helper()
	f.status(id, store.TaskVerified)
	if err := f.s.ApproveTask(f.ctx, id, 1); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) sendBack(id string) {
	f.t.Helper()
	f.status(id, store.TaskVerified)
	if err := f.s.RequestChanges(f.ctx, id, 1, []string{"rename it"}, "changes requested"); err != nil {
		f.t.Fatal(err)
	}
}

// publish marks id published onto the given branch with a publish hook run that printed
// prURL ("" for none).
func (f *fixture) publish(id, onto, prURL string) {
	f.t.Helper()
	f.status(id, store.TaskPublished)
	if err := f.s.SaveBranch(f.ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", PublishedRef: "review/" + id, PublishedSHA: "abc"}); err != nil {
		f.t.Fatal(err)
	}
	g, _ := store.SplitTaskID(id)
	if err := f.s.RecordTaskPublished(f.ctx, g, id, store.TaskPublishedData{SHA: "abc", Ref: "review/" + id, Onto: onto}); err != nil {
		f.t.Fatal(err)
	}
	tail := "pushed\n"
	if prURL != "" {
		tail = "opened pull request " + prURL + ".\n"
	}
	if err := f.s.RecordHookRun(f.ctx, g, id, store.HookRunData{Event: "publish", OutputTail: tail}); err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) ci(id, state string) {
	f.t.Helper()
	g, _ := store.SplitTaskID(id)
	if _, err := f.s.AppendEvent(f.ctx, cistatus.Event, g, id, map[string]any{"sha": "abc", "state": state}); err != nil {
		f.t.Fatal(err)
	}
}

// safe records green CI at the published head of id with the forge reporting it ready and
// mergeable, and makes id ci-green: its PR is safe to merge once its parents landed.
func (f *fixture) safe(id string) {
	f.t.Helper()
	g, _ := store.SplitTaskID(id)
	if _, err := f.s.AppendEvent(f.ctx, cistatus.Event, g, id, map[string]any{"sha": "abc", "state": "success",
		"draft": false, "mergeable": "mergeable"}); err != nil {
		f.t.Fatal(err)
	}
	if _, err := f.s.SetCIStatus(f.ctx, id, "abc", "success"); err != nil {
		f.t.Fatal(err)
	}
}

func TestComputeNeedsItems(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(f *fixture)
		opts  Options // Base defaults to main
		want  []Item
	}{
		{
			name:  "Approve: a draft plan awaits approval",
			setup: func(f *fixture) { f.draft("add login", []string{"a"}) },
			want: []Item{{Kind: KindApprovePlan, GoalID: "g1", Title: "add login", What: "approve the plan",
				Command: "mill plan approve g1", Key: "A"}},
		},
		{
			name:  "Excluded: a draft goal still being planned",
			setup: func(f *fixture) { f.draft("add login") },
		},
		{
			name: "Approve: a verified task awaits review",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.status("g1/a", store.TaskVerified)
			},
			want: []Item{{Kind: KindApproveTask, GoalID: "g1", TaskID: "g1/a", NoPR: true, Title: "Task a", What: "approve for publishing",
				Command: "mill review approve g1/a", Key: "a"}},
		},
		{
			name: "Decide: a sent-back task",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.sendBack("g1/a")
			},
			want: []Item{{Kind: KindDecide, GoalID: "g1", TaskID: "g1/a", NoPR: true, Reason: "changes requested",
				Title: "Task a", What: "retry with the findings, or drop",
				Command: "mill run g1", Key: "r"}},
		},
		{
			name: "Decide: a blocked task with its reason",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.stop("g1/a", store.TaskBlocked, "check failed: go vet reported 2 issues")
			},
			want: []Item{{Kind: KindDecide, GoalID: "g1", TaskID: "g1/a", NoPR: true, Reason: "check failed: go vet reported 2 issues",
				Title: "Task a", What: "fix the cause and retry, or drop; waits for the operator", ClearKind: store.ClearOperator, Clears: "waits for the operator",
				Command: "mill run g1 --retry-blocked", Key: "r"}},
		},
		{
			name: "Decide: a failed task with its reason",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.stop("g1/a", store.TaskFailed, "attempts exhausted: verifier rejected 3 times")
			},
			want: []Item{{Kind: KindDecide, GoalID: "g1", TaskID: "g1/a", NoPR: true, Reason: "attempts exhausted: verifier rejected 3 times",
				Title: "Task a", What: "fix the cause and retry, or drop; waits for the operator", ClearKind: store.ClearOperator, Clears: "waits for the operator",
				Command: "mill run g1 --retry-blocked", Key: "r"}},
		},
		{
			name: "Excluded: a running task",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.status("g1/a", store.TaskRunning)
			},
		},
		{
			name: "Excluded: a task queued behind a dependency",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b", "a"})
				f.status("g1/a", store.TaskRunning)
			},
			opts: Options{RunGoals: func(string) bool { return true }},
			want: []Item{{Kind: KindRunCovers, GoalID: "g1", Title: "goal", Info: true,
				What: "1 task waits; the running mill run (pid 0) covers this goal"}},
		},
		{
			name:  "RunGoal: an approved goal with pending tasks and no live run",
			setup: func(f *fixture) { f.goal([]string{"a"}, []string{"b", "a"}) },
			want: []Item{{Kind: KindRunGoal, GoalID: "g1", Title: "goal", What: "2 tasks wait for a run",
				Command: "mill run g1", Key: "R"}},
		},
		{
			name:  "RunGoal: excluded while a run works on the goal",
			setup: func(f *fixture) { f.goal([]string{"a"}) },
			opts:  Options{RunGoals: func(g string) bool { return g == "g1" }},
			want: []Item{{Kind: KindRunCovers, GoalID: "g1", Title: "goal", Info: true,
				What: "1 task waits; the running mill run (pid 0) covers this goal"}},
		},
		{
			name: "RunGoal: only the goals no run works on",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.goal([]string{"b"})
			},
			opts: Options{RunGoals: func(g string) bool { return g == "g2" }},
			want: []Item{{Kind: KindRunCovers, GoalID: "g2", Title: "goal", Info: true,
				What: "1 task waits; the running mill run (pid 0) covers this goal"},
				{Kind: KindRunGoal, GoalID: "g1", Title: "goal", What: "1 task waits for a run",
					Command: "mill run g1", Key: "R"}},
		},
		{
			name: "RunGoal: excluded when the only pending task was sent back",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.sendBack("g1/a")
			},
			want: []Item{{Kind: KindDecide, GoalID: "g1", TaskID: "g1/a", NoPR: true, Reason: "changes requested",
				Title: "Task a", What: "retry with the findings, or drop",
				Command: "mill run g1", Key: "r"}},
		},
		{
			name: "RunGoal: excluded for draft, done and landed goals",
			setup: func(f *fixture) {
				f.draft("planning")
				g := f.goal([]string{"a"})
				if err := f.s.SetGoalStatus(f.ctx, g, store.GoalDone, ""); err != nil {
					f.t.Fatal(err)
				}
				g = f.goal([]string{"b"})
				if err := f.s.SetGoalStatus(f.ctx, g, store.GoalLanded, ""); err != nil {
					f.t.Fatal(err)
				}
			},
		},
		{
			name: "RunGoal: listed after decide and before approve-task",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b"}, []string{"c"})
				f.status("g1/a", store.TaskVerified)
				f.stop("g1/b", store.TaskBlocked, "conflict")
			},
			want: []Item{
				{Kind: KindDecide, GoalID: "g1", TaskID: "g1/b", NoPR: true, Reason: "conflict",
					Title: "Task b", What: "fix the cause and retry, or drop; waits for the operator", ClearKind: store.ClearOperator, Clears: "waits for the operator", Command: "mill run g1 --retry-blocked", Key: "r"},
				{Kind: KindRunGoal, GoalID: "g1", Title: "goal", What: "1 task waits for a run", Command: "mill run g1", Key: "R"},
				{Kind: KindApproveTask, GoalID: "g1", TaskID: "g1/a", NoPR: true, Title: "Task a", What: "approve for publishing",
					Command: "mill review approve g1/a", Key: "a"},
			},
		},
		{
			name: "AutoPublish: a verified task is not an approve item",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b"})
				f.status("g1/a", store.TaskVerified)
				f.status("g1/b", store.TaskVerified)
			},
			opts: Options{AutoPublish: true},
		},
		{
			name: "Excluded: a task paused at a usage limit",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.stop("g1/a", store.TaskBlocked, "rate limited: the five_hour usage limit was reached; resets at 12:50; run again after that")
			},
		},
		{
			name: "Excluded: an approved task queued to publish",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.approve("g1/a")
			},
		},
		{
			name: "Excluded: landed and dropped tasks",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b"})
				f.status("g1/a", store.TaskLanded)
				f.status("g1/b", store.TaskDropped)
			},
		},
		{
			name: "Merge: two rounds in stack order with CI state passthrough",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b", "a"})
				f.publish("g1/a", "main", "https://github.com/o/r/pull/514")
				f.publish("g1/b", "review/g1/a", "https://github.com/o/r/pull/515")
				f.ci("g1/a", "pending")
				f.safe("g1/a")
			},
			want: []Item{
				{Kind: KindMerge, GoalID: "g1", TaskID: "g1/a", Title: "Task a", What: "review and merge", Command: "merge #514 on the forge", Key: "m",
					PRURL: "https://github.com/o/r/pull/514", PRNumber: 514, CI: "success", CILabel: "ci-green", Round: 1, Mergeable: true},
				{Kind: KindMerge, GoalID: "g1", TaskID: "g1/b", Title: "Task b", What: "waiting: parent g1/a (#514) to land",
					PRURL: "https://github.com/o/r/pull/515", PRNumber: 515, CI: CINone, Round: 2, WaitsFor: []string{"g1/a"}, Info: true},
			},
		},
		{
			name: "Merge: a published task without a PR URL and safe to merge",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.publish("g1/a", "main", "")
				f.safe("g1/a")
			},
			want: []Item{{Kind: KindMerge, GoalID: "g1", TaskID: "g1/a", Title: "Task a", What: "review and merge", Command: "merge the PR on the forge", Key: "m",
				CI: "success", CILabel: "ci-green", Round: 1, Mergeable: true, NoPR: true}},
		},
		{
			name: "Info: a published task with a failing CI waits for the CI fixer",
			setup: func(f *fixture) {
				f.goal([]string{"a"})
				f.publish("g1/a", "main", "")
				f.ci("g1/a", "failure")
			},
			want: []Item{{Kind: KindMerge, GoalID: "g1", TaskID: "g1/a", Title: "Task a", What: "waiting: CI red at abc: checks; the keeper's CI fixer takes it",
				CI: "failure", CILabel: "CI running", Round: 1, NoPR: true, Info: true}},
		},
		{
			name: "Needs ordered by goal newest first, then kind, then task id",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b"}, []string{"c"}, []string{"d"})
				f.publish("g1/a", "main", "https://github.com/o/r/pull/7")
				f.safe("g1/a")
				f.status("g1/c", store.TaskVerified)
				f.status("g1/b", store.TaskVerified)
				f.stop("g1/d", store.TaskBlocked, "conflict")
				f.draft("next", []string{"x"})
			},
			want: []Item{
				{Kind: KindApprovePlan, GoalID: "g2", Title: "next", What: "approve the plan", Command: "mill plan approve g2", Key: "A"},
				{Kind: KindDecide, GoalID: "g1", TaskID: "g1/d", NoPR: true, Reason: "conflict",
					Title: "Task d", What: "fix the cause and retry, or drop; waits for the operator", ClearKind: store.ClearOperator, Clears: "waits for the operator", Command: "mill run g1 --retry-blocked", Key: "r"},
				{Kind: KindApproveTask, GoalID: "g1", TaskID: "g1/b", NoPR: true, Title: "Task b", What: "approve for publishing",
					Command: "mill review approve g1/b", Key: "a"},
				{Kind: KindApproveTask, GoalID: "g1", TaskID: "g1/c", NoPR: true, Title: "Task c", What: "approve for publishing",
					Command: "mill review approve g1/c", Key: "a"},
				{Kind: KindMerge, GoalID: "g1", TaskID: "g1/a", Title: "Task a", What: "review and merge", Command: "merge #7 on the forge", Key: "m",
					PRURL: "https://github.com/o/r/pull/7", PRNumber: 7, CI: "success", CILabel: "ci-green", Round: 1, Mergeable: true},
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(f)
			opts := tc.opts
			opts.Base = "main"
			got, err := Compute(f.ctx, f.s, opts)
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if len(got) == 0 && len(tc.want) == 0 {
				return
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Compute:\n got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestNeedsWhatOmitsTaskIDAndTitle(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c"}, []string{"d"}, []string{"e"}, []string{"f", "e"})
	f.status("g1/a", store.TaskVerified)
	f.sendBack("g1/b")
	f.stop("g1/c", store.TaskBlocked, "conflict")
	f.stop("g1/d", store.TaskFailed, "attempts exhausted")
	f.publish("g1/e", "main", "https://github.com/o/r/pull/514")
	f.publish("g1/f", "review/g1/e", "https://github.com/o/r/pull/515")
	f.safe("g1/e")
	f.draft("add login", []string{"x"})
	got, err := Compute(f.ctx, f.s, Options{Base: "main"})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	want := map[string]string{
		"g2":   "approve the plan",
		"g1/a": "approve for publishing",
		"g1/b": "retry with the findings, or drop",
		"g1/c": "fix the cause and retry, or drop; waits for the operator",
		"g1/d": "fix the cause and retry, or drop; waits for the operator",
		"g1/e": "review and merge",
		"g1/f": "waiting: parent g1/e (#514) to land",
	}
	if len(got) != len(want) {
		t.Fatalf("Compute returned %d items, want %d: %+v", len(got), len(want), got)
	}
	for _, it := range got {
		id := it.TaskID
		if id == "" {
			id = it.GoalID
		}
		if it.Title == "" {
			t.Errorf("%s (%s): Title is empty", id, it.Kind)
		}
		if strings.Contains(it.What, id) || strings.Contains(it.What, it.Title) {
			t.Errorf("%s (%s): What %q contains the id or the title %q", id, it.Kind, it.What, it.Title)
		}
		if it.What != want[id] {
			t.Errorf("%s (%s): What = %q, want %q", id, it.Kind, it.What, want[id])
		}
	}
}

func TestComputeNeedsOnlyReadsTheStore(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c"})
	f.status("g1/a", store.TaskVerified)
	f.stop("g1/b", store.TaskBlocked, "conflict")
	f.publish("g1/c", "main", "https://github.com/o/r/pull/9")
	f.draft("next", []string{"x"})

	snapshot := func() (any, []store.Event) {
		var tasks []store.Task
		for _, g := range []string{"g1", "g2"} {
			ts, err := f.s.GoalTasks(f.ctx, g)
			if err != nil {
				t.Fatal(err)
			}
			tasks = append(tasks, ts...)
		}
		goals, err := f.s.ListGoals(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		claims, err := f.s.ClaimedTasks(f.ctx)
		if err != nil {
			t.Fatal(err)
		}
		evs, err := f.s.Events(f.ctx, 0, 100000)
		if err != nil {
			t.Fatal(err)
		}
		return []any{tasks, goals, claims}, evs
	}
	beforeState, beforeEvents := snapshot()
	items, err := Compute(f.ctx, f.s, Options{Base: "main"})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(items) != 4 {
		t.Fatalf("Compute returned %d items, want 4: %+v", len(items), items)
	}
	afterState, afterEvents := snapshot()
	if !reflect.DeepEqual(beforeState, afterState) {
		t.Fatalf("Compute changed the store:\nbefore %+v\nafter  %+v", beforeState, afterState)
	}
	if len(afterEvents) != len(beforeEvents) {
		t.Fatalf("Compute appended %d events", len(afterEvents)-len(beforeEvents))
	}
}

func TestComputeAutoPublishListsNoApproveTaskButManualDoes(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.status("g1/a", store.TaskVerified)
	auto, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(auto) != 0 {
		t.Fatalf("with AutoPublish Compute = %+v, want no items", auto)
	}
	manual, err := Compute(f.ctx, f.s, Options{Base: "main"})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	want := []Item{{Kind: KindApproveTask, GoalID: "g1", TaskID: "g1/a", NoPR: true, Title: "Task a", What: "approve for publishing",
		Command: "mill review approve g1/a", Key: "a"}}
	if !reflect.DeepEqual(manual, want) {
		t.Fatalf("manual Compute:\n got %+v\nwant %+v", manual, want)
	}
}

func TestComputeMergeItemNamesThePRAndCarriesItsURL(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "https://github.com/o/r/pull/514")
	f.safe("g1/a")
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(got) != 1 || got[0].What != "review and merge" || got[0].PRURL != "https://github.com/o/r/pull/514" {
		t.Fatalf("Compute = %+v, want one merge item \"review and merge\" with its PR URL", got)
	}
}

func TestNeedsStackedPRWaitsForParent(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c", "a"}, []string{"d", "a", "b"}, []string{"e"}, []string{"f", "e"})
	f.publish("g1/a", "main", "https://github.com/o/r/pull/514")
	f.publish("g1/b", "main", "https://github.com/o/r/pull/515")
	f.publish("g1/c", "review/g1/a", "https://github.com/o/r/pull/516")
	f.publish("g1/d", "review/g1/a", "https://github.com/o/r/pull/517")
	f.publish("g1/e", "main", "")
	f.publish("g1/f", "review/g1/e", "")
	for _, id := range []string{"g1/a", "g1/b", "g1/c", "g1/d", "g1/e", "g1/f"} {
		f.safe(id)
	}
	got, err := Compute(f.ctx, f.s, Options{Base: "main", AutoPublish: true})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	type view struct {
		What      string
		Mergeable bool
		WaitsFor  []string
	}
	want := map[string]view{
		"g1/a": {What: "review and merge", Mergeable: true},
		"g1/b": {What: "review and merge", Mergeable: true},
		"g1/c": {What: "waiting: parent g1/a (#514) to land", WaitsFor: []string{"g1/a"}},
		"g1/d": {What: "waiting: parent g1/a (#514) to land", WaitsFor: []string{"g1/a", "g1/b"}},
		"g1/e": {What: "review and merge", Mergeable: true},
		"g1/f": {What: "waiting: parent g1/e to land", WaitsFor: []string{"g1/e"}},
	}
	gotView := map[string]view{}
	for _, it := range got {
		gotView[it.TaskID] = view{What: it.What, Mergeable: it.Mergeable, WaitsFor: it.WaitsFor}
		if strings.HasPrefix(it.What, "review and merge") != it.Mergeable {
			t.Errorf("%s: What %q with Mergeable %v", it.TaskID, it.What, it.Mergeable)
		}
		if it.Mergeable == it.Info || (it.Info && (it.Command != "" || it.Key != "")) {
			t.Errorf("%s: Mergeable %v, Info %v, Command %q, Key %q", it.TaskID, it.Mergeable, it.Info, it.Command, it.Key)
		}
	}
	if !reflect.DeepEqual(gotView, want) {
		t.Fatalf("merge items:\n got %+v\nwant %+v", gotView, want)
	}
	raw, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{`"task_id":"g1/a"`, `"mergeable":true`, `"waits_for":["g1/a","g1/b"]`} {
		if !strings.Contains(string(raw), s) {
			t.Errorf("JSON %s lacks %s", raw, s)
		}
	}
}

func TestComputeRunGoalUnlessARunWorksOnTheGoal(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	want := []Item{{Kind: KindRunGoal, GoalID: "g1", Title: "goal", What: "1 task waits for a run", Command: "mill run g1", Key: "R"}}
	for _, opts := range []Options{{}, {RunGoals: func(string) bool { return false }}} {
		opts.Base = "main"
		got, err := Compute(f.ctx, f.s, opts)
		if err != nil {
			t.Fatalf("Compute: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("Compute:\n got %+v\nwant %+v", got, want)
		}
	}
	got, err := Compute(f.ctx, f.s, Options{Base: "main", RunGoals: func(g string) bool { return g == "g1" }})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(got) != 1 || got[0].Kind != KindRunCovers || got[0].Command != "" {
		t.Fatalf("with a run on g1 Compute = %+v, want only the run-covers item", got)
	}
}
