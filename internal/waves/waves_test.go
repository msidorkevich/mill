package waves

import (
	"context"
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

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

// goal creates and approves a goal whose tasks are given as "id:dep,dep" (deps optional).
func (f *fixture) goal(tasks ...[]string) string {
	f.t.Helper()
	var specs []taskspec.Spec
	for _, tk := range tasks {
		specs = append(specs, taskspec.Spec{ID: tk[0], Title: tk[0], Kind: "implement", Spec: tk[0],
			Acceptance: []string{tk[0]}, Checks: []string{}, Owns: []string{tk[0] + ".txt"},
			DependsOn: append([]string{}, tk[1:]...), Size: "S"})
	}
	g, err := f.s.CreateGoal(f.ctx, "goal", nil)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := f.s.ApproveGoal(f.ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: specs}); err != nil {
		f.t.Fatal(err)
	}
	return g.ID
}

// publish marks id published on review/<id> onto the given branch with a publish hook run
// that printed prURL ("" for none).
func (f *fixture) publish(id, onto, prURL string) {
	f.t.Helper()
	storetest.SetStatus(f.t, f.s, id, store.TaskPublished)
	if err := f.s.SaveBranch(f.ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", PublishedRef: "review/" + id, PublishedSHA: "abc"}); err != nil {
		f.t.Fatal(err)
	}
	g, _ := store.SplitTaskID(id)
	if err := f.s.RecordTaskPublished(f.ctx, g, id, store.TaskPublishedData{Ref: "review/" + id, Onto: onto}); err != nil {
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

func (f *fixture) land(id string) {
	f.t.Helper()
	storetest.SetStatus(f.t, f.s, id, store.TaskLanded)
}

func (f *fixture) approve(id string) {
	f.t.Helper()
	storetest.SetStatus(f.t, f.s, id, store.TaskVerified)
	if err := f.s.ApproveTask(f.ctx, id, 1); err != nil {
		f.t.Fatal(err)
	}
}

// task is an open review branch onto onto; it is mergeable unless onto is a review branch.
func task(id, pr, onto string, waitFor ...string) Task {
	g, _ := store.SplitTaskID(id)
	return Task{TaskID: id, GoalID: g, PRURL: pr, ReviewBranch: "review/" + id, TargetBranch: onto,
		WaitFor: append([]string{}, waitFor...), Mergeable: !strings.HasPrefix(onto, "review/")}
}

func TestComputeRoundsAndQueued(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		setup func(f *fixture)
		goal  string
		want  Doc
	}{
		{
			name: "independent PRs form a single round",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b"})
				f.publish("g1/a", "main", "https://example.test/pr/1")
				f.publish("g1/b", "main", "")
			},
			want: Doc{Rounds: []Round{{Round: 1, Tasks: []Task{
				task("g1/a", "https://example.test/pr/1", "main"),
				task("g1/b", "", "main"),
			}}}, Queued: []Queued{}},
		},
		{
			name: "a stacked chain gives round 2",
			setup: func(f *fixture) {
				f.goal([]string{"x"}, []string{"a", "x"}, []string{"b", "a"})
				f.land("g1/x")
				f.publish("g1/a", "main", "https://example.test/pr/1")
				f.publish("g1/b", "review/g1/a", "https://example.test/pr/2")
			},
			want: Doc{Rounds: []Round{
				{Round: 1, Tasks: []Task{task("g1/a", "https://example.test/pr/1", "main")}},
				{Round: 2, Tasks: []Task{task("g1/b", "https://example.test/pr/2", "review/g1/a", "g1/a")}},
			}, Queued: []Queued{}},
		},
		{
			name: "a goal filter lists only that goal's rounds under their numbers",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b", "a"}, []string{"c", "b"})
				f.goal([]string{"p"}, []string{"q", "p"})
				f.publish("g1/a", "main", "")
				f.publish("g1/b", "review/g1/a", "")
				f.publish("g1/c", "review/g1/b", "")
				f.publish("g2/p", "main", "")
				f.publish("g2/q", "review/g2/p", "")
			},
			goal: "g2",
			want: Doc{Rounds: []Round{
				{Round: 1, Tasks: []Task{task("g2/p", "", "main")}},
				{Round: 2, Tasks: []Task{task("g2/q", "", "review/g2/p", "g2/p")}},
			}, Queued: []Queued{}},
		},
		{
			name: "a goal filter drops rounds holding only other goals' tasks",
			setup: func(f *fixture) {
				f.goal([]string{"a"}, []string{"b", "a"}, []string{"c", "b"})
				f.goal([]string{"p"})
				f.publish("g1/a", "main", "")
				f.publish("g1/b", "review/g1/a", "")
				f.publish("g1/c", "review/g1/b", "")
				f.publish("g2/p", "main", "")
			},
			goal: "g2",
			want: Doc{Rounds: []Round{{Round: 1, Tasks: []Task{task("g2/p", "", "main")}}}, Queued: []Queued{}},
		},
		{
			name: "an approval waits on its unlanded parent",
			setup: func(f *fixture) {
				f.goal([]string{"x"}, []string{"a"}, []string{"b", "x", "a"})
				f.land("g1/x")
				f.publish("g1/a", "main", "https://example.test/pr/1")
				f.approve("g1/b")
			},
			want: Doc{
				Rounds: []Round{{Round: 1, Tasks: []Task{task("g1/a", "https://example.test/pr/1", "main")}}},
				Queued: []Queued{{TaskID: "g1/b", GoalID: "g1", After: []string{"g1/a"}}},
			},
		},
		{
			name: "an approval whose parents landed is not queued",
			setup: func(f *fixture) {
				f.goal([]string{"x"}, []string{"b", "x"})
				f.land("g1/x")
				f.approve("g1/b")
			},
			want: Doc{Rounds: []Round{}, Queued: []Queued{}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := newFixture(t)
			tc.setup(f)
			got, err := Compute(f.ctx, f.s, "main", tc.goal)
			if err != nil {
				t.Fatalf("Compute: %v", err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("Compute:\n got %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

func TestComputeTargetsFirstOpenParentWithoutRecordedOnto(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "", "")
	f.publish("g1/b", "", "")
	got, err := Compute(f.ctx, f.s, "trunk", "")
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	want := []Round{
		{Round: 1, Tasks: []Task{task("g1/a", "", "trunk")}},
		{Round: 2, Tasks: []Task{task("g1/b", "", "review/g1/a", "g1/a")}},
	}
	if !reflect.DeepEqual(got.Rounds, want) {
		t.Fatalf("rounds:\n got %+v\nwant %+v", got.Rounds, want)
	}
}

func TestWavesStackedTaskNotMergeable(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"}, []string{"c"})
	f.publish("g1/a", "main", "https://example.test/pull/1")
	f.publish("g1/b", "review/g1/a", "https://example.test/pull/2")
	f.publish("g1/c", "main", "")
	got, err := Compute(f.ctx, f.s, "main", "")
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	mergeable := map[string]bool{}
	for _, r := range got.Rounds {
		for _, tk := range r.Tasks {
			mergeable[tk.TaskID] = tk.Mergeable
		}
	}
	want := map[string]bool{"g1/a": true, "g1/b": false, "g1/c": true}
	if !reflect.DeepEqual(mergeable, want) {
		t.Fatalf("mergeable by task = %v, want %v", mergeable, want)
	}
	raw, err := json.Marshal(got.Rounds[1].Tasks[0])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"mergeable":false`) {
		t.Fatalf("stacked task JSON %s lacks \"mergeable\":false", raw)
	}
}

func TestComputeKeepsPRURLAfterFailedRun(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", "https://example.test/pr/1")
	if err := f.s.RecordHookRun(f.ctx, "g1", "g1/a", store.HookRunData{Event: "update", ExitCode: 1, OutputTail: "https://example.test/bad"}); err != nil {
		t.Fatal(err)
	}
	doc, err := Compute(f.ctx, f.s, "main", "")
	if err != nil {
		t.Fatal(err)
	}
	if len(doc.Rounds) != 1 || len(doc.Rounds[0].Tasks) != 1 || doc.Rounds[0].Tasks[0].PRURL != "https://example.test/pr/1" {
		t.Fatalf("Compute = %+v; want g1/a with PR https://example.test/pr/1", doc.Rounds)
	}
}

func TestComputeRoundsIncludeCIGreenAndCIRedTasks(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	f.publish("g1/a", "main", "")
	f.publish("g1/b", "review/g1/a", "")
	want := Doc{Rounds: []Round{
		{Round: 1, Tasks: []Task{task("g1/a", "", "main")}},
		{Round: 2, Tasks: []Task{task("g1/b", "", "review/g1/a", "g1/a")}},
	}, Queued: []Queued{}}
	for _, statuses := range [][2]string{{store.TaskCIGreen, store.TaskCIRed}, {store.TaskCIRed, store.TaskCIGreen}} {
		storetest.SetStatus(t, f.s, "g1/a", statuses[0])
		storetest.SetStatus(t, f.s, "g1/b", statuses[1])
		got, err := Compute(f.ctx, f.s, "main", "")
		if err != nil {
			t.Fatalf("Compute: %v", err)
		}
		if !reflect.DeepEqual(got, want) {
			t.Errorf("a %s, b %s: Compute = %+v, want %+v", statuses[0], statuses[1], got, want)
		}
	}
}
