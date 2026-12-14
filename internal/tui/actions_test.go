package tui

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// actStore opens a store with g1 (approved) whose tasks are v (verified, one attempt, a
// worktree at /wt/v), run (running), b (blocked), p (pending, never run), s (sent back by
// review changes) and l (landed), and g2 (a draft with a plan awaiting approval).
func actStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g1, err := s.CreateGoal(ctx, "Actions", nil)
	if err != nil {
		t.Fatal(err)
	}
	ids := []string{"v", "run", "b", "p", "s", "l"}
	var specs []taskspec.Spec
	for _, id := range ids {
		specs = append(specs, spec(id))
	}
	if err := s.ApproveGoal(ctx, g1.ID, plan.Plan{Goal: "Actions", Tasks: specs}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.StartAttempt(ctx, "g1/v", 1, "implementer"); err != nil {
		t.Fatal(err)
	}
	for id, st := range map[string]string{"g1/v": store.TaskVerified, "g1/run": store.TaskRunning,
		"g1/b": store.TaskBlocked, "g1/s": store.TaskRunning, "g1/l": store.TaskLanded} {
		storetest.SetStatus(t, s, id, st)
	}
	if err := s.RequestChanges(ctx, "g1/s", 1, []string{"redo it"}, "changes requested"); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveBranch(ctx, store.Branch{TaskID: "g1/v", Name: "mill/g1/v", Base: "master", Worktree: "/wt/v"}); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(plan.Plan{Goal: "Draft", Tasks: []taskspec.Spec{spec("d")}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.CreateGoal(ctx, "Draft", raw); err != nil {
		t.Fatal(err)
	}
	return s
}

// actItems are the Needs-you items of actStore, in pane order.
func actItems() []needs.Item {
	return []needs.Item{
		{Kind: needs.KindApprovePlan, GoalID: "g2", Title: "Draft", What: "approve the plan", Key: "A"},
		{Kind: needs.KindDecide, GoalID: "g1", TaskID: "g1/b", Title: "B", What: "fix the cause and retry, or drop", Key: "r"},
		{Kind: needs.KindDecide, GoalID: "g1", TaskID: "g1/s", Title: "S", What: "retry with the findings, or drop", Key: "r"},
		{Kind: needs.KindApproveTask, GoalID: "g1", TaskID: "g1/v", Title: "V", What: "approve for publishing", Key: "a"},
		{Kind: needs.KindApproveTask, GoalID: "g1", TaskID: "g1/run", Title: "RUN", What: "approve for publishing", Key: "a"},
		{Kind: needs.KindApproveTask, GoalID: "g1", TaskID: "g1/p", Title: "P", What: "approve for publishing", Key: "a"},
		{Kind: needs.KindApproveTask, GoalID: "g1", TaskID: "g1/l", Title: "L", What: "approve for publishing", Key: "a"},
	}
}

// actRig is a model over actStore with recorders for the shell o opens and the editor c runs.
type actRig struct {
	m      *Model
	f      *FakeRunner
	shell  *[][2]string
	edited *[]string
	needs  *atomic.Int32 // number of Needs reads
	items  *atomic.Pointer[[]needs.Item]
}

func actModel(t *testing.T, s Store) *actRig {
	t.Helper()
	r := &actRig{f: NewFakeRunner(), shell: &[][2]string{}, edited: &[]string{},
		needs: &atomic.Int32{}, items: &atomic.Pointer[[]needs.Item]{}}
	items := actItems()
	r.items.Store(&items)
	env := map[string]string{"EDITOR": "vi"}
	r.m = New(Options{
		Store:    s,
		Paths:    project.PathsAt(t.TempDir()),
		Runner:   r.f,
		Now:      func() time.Time { return clock },
		Getenv:   func(k string) string { return env[k] },
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Edit:     stubEditor("please rename it\n", nil, r.edited),
		TempDir:  t.TempDir(),
		ShellCmd: func(sh, dir string) *exec.Cmd {
			*r.shell = append(*r.shell, [2]string{sh, dir})
			return exec.Command("true")
		},
		Needs: func(context.Context) ([]needs.Item, error) {
			r.needs.Add(1)
			return *r.items.Load(), nil
		},
		PollInterval: time.Hour, // polls come from the actions under test, not the ticker
	})
	r.m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(r.m, clock)
	return r
}

// actSelectTask focuses the Tasks pane of g1 and selects task id.
func actSelectTask(t *testing.T, r *actRig, id string) {
	t.Helper()
	actSelectGoal(t, r, "g1")
	press(r.m, "tab")
	for range len(r.m.tasks.rows) {
		if r.m.tasks.SelectedTask() == id {
			return
		}
		press(r.m, "down")
	}
	if r.m.tasks.SelectedTask() != id {
		t.Fatalf("task %s is not in the Tasks pane", id)
	}
}

// actSelectGoal selects goal id in the focused Goals pane.
func actSelectGoal(t *testing.T, r *actRig, id string) {
	t.Helper()
	for range len(r.m.snap.Goals) {
		if g, _ := r.m.goals.selected(); g.ID == id {
			return
		}
		press(r.m, "down")
	}
	if g, _ := r.m.goals.selected(); g.ID != id {
		t.Fatalf("goal %s is not in the Goals pane", id)
	}
}

// actSelectItem focuses the Needs you pane and selects the item of task id (a goal id selects
// the goal-level item).
func actSelectItem(t *testing.T, r *actRig, id string) {
	t.Helper()
	press(r.m, "tab", "tab")
	for range len(r.m.needs.items) {
		if tid, it := r.m.needs.selected(); tid == id || (tid == "" && it.GoalID == id) {
			return
		}
		press(r.m, "down")
	}
	if tid, it := r.m.needs.selected(); tid != id && it.GoalID != id {
		t.Fatalf("no Needs-you item for %s", id)
	}
}

// actStatus returns the status line, or "" when it is not shown.
func actStatus(m *Model) string {
	lines := dashLines(m)
	if len(lines) < 2 || !strings.HasPrefix(lines[len(lines)-2], "✗ ") {
		return ""
	}
	return lines[len(lines)-2]
}

// actPanes runs fn once with the task selected in the Tasks pane and once with its Needs-you
// item selected.
func actPanes(t *testing.T, id string, fn func(t *testing.T, r *actRig)) {
	for _, pane := range []string{"tasks", "needs"} {
		t.Run(pane, func(t *testing.T) {
			r := actModel(t, actStore(t))
			if pane == "tasks" {
				actSelectTask(t, r, id)
			} else {
				actSelectItem(t, r, id)
			}
			fn(t, r)
		})
	}
}

func TestActionKeysOnAllowedSelectionStartCLICommands(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, task string
		keys       []string
		want       []string
	}{
		{"approve", "g1/v", []string{"a"}, []string{"review", "approve", "g1/v"}},
		{"reject", "g1/v", []string{"x", "too", " ", "big", "enter"}, []string{"review", "reject", "g1/v", "-m", "too big"}},
		{"retry blocked", "g1/b", []string{"r"}, []string{"task", "retry", "g1/b"}},
		{"retry sent back", "g1/s", []string{"r"}, []string{"run", "g1", "--retry-blocked"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			actPanes(t, tc.task, func(t *testing.T, r *actRig) {
				drain(r.m, press(r.m, tc.keys...))
				if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], tc.want) {
					t.Errorf("starts = %q, want [%q]", got, tc.want)
				}
				if s := actStatus(r.m); s != "" {
					t.Errorf("status line = %q, want none", s)
				}
			})
		})
	}
}

func TestActionChangesOpensEditorThenStartsReviewChanges(t *testing.T) {
	t.Parallel()
	actPanes(t, "g1/v", func(t *testing.T, r *actRig) {
		drain(r.m, press(r.m, "c"))
		if len(*r.edited) != 1 || !strings.HasPrefix((*r.edited)[0], "vi ") {
			t.Fatalf("editor runs = %q, want one run of $EDITOR", *r.edited)
		}
		got := starts(r.f)
		if len(got) != 1 || len(got[0]) != 5 || !slices.Equal(got[0][:4], []string{"review", "changes", "g1/v", "--file"}) {
			t.Fatalf("starts = %q, want review changes g1/v --file <comments>", got)
		}
		if want := strings.TrimPrefix((*r.edited)[0], "vi "); got[0][4] != want {
			t.Errorf("--file %s, want the edited file %s", got[0][4], want)
		}
	})
}

func TestActionOpenWorktreeRunsShellInTaskWorktree(t *testing.T) {
	t.Parallel()
	actPanes(t, "g1/v", func(t *testing.T, r *actRig) {
		if cmd := press(r.m, "o"); cmd == nil {
			t.Fatal("o returned no command")
		}
		if want := [][2]string{{"/bin/sh", "/wt/v"}}; !slices.Equal(*r.shell, want) {
			t.Errorf("shell = %v, want %v", *r.shell, want)
		}
	})
}

func TestActionLogOpensDetailWithLatestAttemptLog(t *testing.T) {
	t.Parallel()
	actPanes(t, "g1/v", func(t *testing.T, r *actRig) {
		drain(r.m, press(r.m, "l"))
		if r.m.overlay != overlayDetail || r.m.detail.SelectedTask() != "g1/v" {
			t.Fatalf("l did not open the detail of g1/v (overlay %d, task %q)", r.m.overlay, r.m.detail.SelectedTask())
		}
		if v := screen(r.m); !strings.Contains(v, "Log of the latest attempt") {
			t.Errorf("the detail does not show the log:\n%s", v)
		}
		calls := r.f.Calls()
		if len(calls) == 0 || !slices.Equal(calls[0].Args, []string{"task", "show", "g1/v", "--json"}) {
			t.Errorf("calls = %v, want the detail read through mill task show", calls)
		}
	})
}

func TestActionApprovePlanOnDraftGoal(t *testing.T) {
	t.Parallel()
	want := []string{"plan", "approve", "g2"}
	for name, sel := range map[string]func(t *testing.T, r *actRig){
		"goals A":     func(t *testing.T, r *actRig) { actSelectGoal(t, r, "g2") },
		"goals enter": func(t *testing.T, r *actRig) { actSelectGoal(t, r, "g2") },
		"tasks":       func(t *testing.T, r *actRig) { actSelectGoal(t, r, "g2"); press(r.m, "tab") },
		"needs":       func(t *testing.T, r *actRig) { actSelectItem(t, r, "g2") },
	} {
		t.Run(name, func(t *testing.T) {
			r := actModel(t, actStore(t))
			sel(t, r)
			key := "A"
			if name == "goals enter" {
				key = "enter"
			}
			drain(r.m, press(r.m, key))
			if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], want) {
				t.Errorf("starts = %q, want [%q]", got, want)
			}
		})
	}
}

// actAssertRefused checks the status line shows want and that nothing ran.
func actAssertRefused(t *testing.T, r *actRig, want string) {
	t.Helper()
	if got := actStatus(r.m); got != "✗ "+want {
		t.Errorf("status line = %q, want %q\n%s", got, "✗ "+want, screen(r.m))
	}
	if calls := r.f.Calls(); len(calls) != 0 {
		t.Errorf("calls = %v, want none", calls)
	}
	if len(*r.shell) != 0 || len(*r.edited) != 0 {
		t.Errorf("shell = %v, editor = %v, want neither", *r.shell, *r.edited)
	}
	if r.m.overlay != overlayNone || r.m.acts.capturing() {
		t.Errorf("an overlay or input opened (overlay %d, reject input %v)", r.m.overlay, r.m.acts.capturing())
	}
}

func TestRefusedActionShowsReasonAndRunsNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		key, task, want string
	}{
		{"a", "g1/run", "approve g1/run: task is running; wait for it to be verified"},
		{"a", "g1/l", "approve g1/l: task is landed; it is already on the base branch"},
		{"c", "g1/p", "changes g1/p: task is pending; it has to run and be verified first"},
		{"x", "g1/run", "reject g1/run: task is running; wait for it to be verified"},
		{"r", "g1/v", "retry g1/v: task is verified; review it instead (a approve, c changes, x reject)"},
		{"r", "g1/p", "retry g1/p: task is pending; it runs with the next run of its goal (R in Goals)"},
		{"o", "g1/p", "open worktree g1/p: task has not run yet, so it has no worktree"},
		{"l", "g1/p", "log g1/p: task has no attempts yet, so there is no log"},
		{"A", "g1/v", "approve plan g1: goal is approved; only a draft plan can be approved"},
	} {
		t.Run(tc.key+" "+tc.task, func(t *testing.T) {
			actPanes(t, tc.task, func(t *testing.T, r *actRig) {
				if tc.key == "A" && r.m.focus == paneNeeds {
					// A on a task item names the item's goal and says it is not a plan.
					drain(r.m, press(r.m, "A"))
					actAssertRefused(t, r, `approve plan g1: the selected item is not a plan to approve; select an "approve the plan" item or the goal in Goals`)
					return
				}
				drain(r.m, press(r.m, tc.key))
				actAssertRefused(t, r, tc.want)
			})
		})
	}
}

func TestRefusedActionInGoalsPaneSaysNoTaskSelected(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"a", "c", "x", "r", "o", "l"} {
		t.Run(key, func(t *testing.T) {
			r := actModel(t, actStore(t))
			actSelectGoal(t, r, "g1")
			drain(r.m, press(r.m, key))
			actAssertRefused(t, r, actionVerbs[key]+": no task selected; select a task in the Tasks or Needs you pane (A approves a plan)")
		})
	}
}

func TestRefusedActionOnPlanItemPointsToA(t *testing.T) {
	t.Parallel()
	for _, key := range []string{"a", "c", "x", "r", "o", "l"} {
		t.Run(key, func(t *testing.T) {
			r := actModel(t, actStore(t))
			actSelectItem(t, r, "g2")
			drain(r.m, press(r.m, key))
			actAssertRefused(t, r, actionVerbs[key]+" g2: the item is a plan, not a task; press A to approve the plan")
		})
	}
}

func TestRefusedActionWithEmptyPanes(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time { return clock }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, tc := range []struct{ tabs, key, want string }{
		{"", "A", "approve plan: no goal selected; select a goal in the Goals pane"},
		{"tab", "a", "approve: no task selected; select a task in the Tasks or Needs you pane"},
		{"tab tab", "r", "retry: no task selected; select a task in the Tasks or Needs you pane"},
		{"tab tab", "A", "approve plan: no goal selected; select a goal in the Goals pane"},
	} {
		t.Run(tc.tabs+" "+tc.key, func(t *testing.T) {
			r := actModel(t, s)
			empty := []needs.Item{}
			r.items.Store(&empty)
			asyncSettle(r.m, r.m.poll()) // Needs changed without a store write: a tick would not recompute it
			if tc.tabs != "" {
				press(r.m, strings.Fields(tc.tabs)...)
			}
			drain(r.m, press(r.m, tc.key))
			actAssertRefused(t, r, tc.want)
		})
	}
}

func TestRefusalIsClearedByTheNextKey(t *testing.T) {
	t.Parallel()
	r := actModel(t, actStore(t))
	actSelectTask(t, r, "g1/run")
	press(r.m, "a")
	if actStatus(r.m) == "" {
		t.Fatal("no refusal shown")
	}
	press(r.m, "down")
	if s := actStatus(r.m); s != "" {
		t.Errorf("status line = %q after the next key, want none", s)
	}
}

func TestDashboardActionFinishedPollsAndRefreshesPanes(t *testing.T) {
	t.Parallel()
	for _, pane := range []string{"tasks", "needs"} {
		t.Run(pane, func(t *testing.T) {
			s := actStore(t)
			r := actModel(t, s)
			if pane == "tasks" {
				actSelectTask(t, r, "g1/v")
			} else {
				actSelectItem(t, r, "g1/v")
			}
			cmd := press(r.m, "a")
			if cmd == nil {
				t.Fatal("a started nothing")
			}
			// What the finished command changed: the task is published and Needs has a merge item.
			storetest.SetStatus(t, s, "g1/v", store.TaskPublished)
			items := append(actItems(), needs.Item{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/v", What: "review and merge PR #514 first"})
			r.items.Store(&items)
			before := r.needs.Load()
			drain(r.m, cmd) // the command's procDoneMsg, without any tick
			if r.needs.Load() == before {
				t.Error("Needs was not read again after the command finished")
			}
			v := screen(r.m)
			if !strings.Contains(v, "review and merge PR #514") {
				t.Errorf("the Needs you pane did not refresh:\n%s", v)
			}
			if !strings.Contains(v, "✓ mill review approve g1/v: exit code 0") {
				t.Errorf("the output panel lacks the finished command:\n%s", v)
			}
			// The Tasks pane has the new status too: r's refusal names it.
			if pane == "tasks" {
				press(r.m, "r")
				if got := actStatus(r.m); !strings.Contains(got, "task is published") {
					t.Errorf("status line = %q, want the refreshed status published", got)
				}
			}
		})
	}
}
