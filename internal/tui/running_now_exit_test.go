package tui

import (
	"context"
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/nowrun"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// rnxMaxGates is the gate slot limit the Running now pane reads queued waits with.
const rnxMaxGates = 2

// rnxMaxAgents is the agent limit the Running now pane reads queued waits with.
const rnxMaxAgents = 2

// rnxStore opens a temporary store on the injected clock, in which every claim is alive, and
// seeds it with one row of each kind: a running gate on g1/a, a queued gate on g1/c, an
// implement attempt on g1/b, a task rebase claim on g1/d resolving conflicts, and a published
// g1/e waiting for a combined check with g2/a.
func rnxStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return clock },
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })

	g1, err := s.CreateGoal(ctx, "Build the widget", nil)
	if err != nil {
		t.Fatal(err)
	}
	p1 := plan.Plan{Goal: "Build the widget", Tasks: []taskspec.Spec{spec("a"), spec("b", "a"), spec("c", "a"), spec("d", "a"), spec("e", "a")}}
	if err := s.ApproveGoal(ctx, g1.ID, p1); err != nil {
		t.Fatal(err)
	}
	g2, err := s.CreateGoal(ctx, "Polish the docs", nil)
	if err != nil {
		t.Fatal(err)
	}
	p2 := plan.Plan{Goal: "Polish the docs", Tasks: []taskspec.Spec{spec("a")}}
	if err := s.ApproveGoal(ctx, g2.ID, p2); err != nil {
		t.Fatal(err)
	}

	gate := store.Claimer{Owner: "gate-owner", PID: 101, Command: "run", Executable: "mill"}
	if _, _, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: "g1/a"}, clock); err != nil {
		t.Fatal(err)
	}
	cmd, ok, err := s.ClaimCommandPending(ctx, gate, clock)
	if err != nil || !ok {
		t.Fatalf("claim the gate on g1/a: ok=%v err=%v", ok, err)
	}
	if err := s.StartCommand(ctx, cmd.ID, gate.Owner, clock); err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: "g1/c"}, clock); err != nil {
		t.Fatal(err)
	}

	in := agentcmd.Input{Task: "g1/b", Attempt: 1, Role: "implementer"}
	input, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	agent, _, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandAgent, TaskID: in.Task, Key: agentcmd.Key(in), Input: input}, clock)
	if err != nil {
		t.Fatal(err)
	}
	runner := store.Claimer{Owner: "agent-owner", PID: 103, Command: "run", Executable: "mill"}
	if _, ok, err := s.ClaimCommandPending(ctx, runner, clock, store.ClaimFilter{Kinds: []string{store.CommandAgent}, IDs: []int64{agent}}); err != nil || !ok {
		t.Fatalf("claim the agent of g1/b: ok=%v err=%v", ok, err)
	}
	if err := s.StartCommand(ctx, agent, runner.Owner, clock); err != nil {
		t.Fatal(err)
	}

	rebase := store.Claimer{Owner: "rebase-owner", PID: 202, Command: "task rebase", Executable: "mill"}
	if err := s.ClaimTasks(ctx, rebase, []string{"g1/d"}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetMovePhase(ctx, "g1/d", store.MovePhaseResolving([]string{"d.go"}), ""); err != nil {
		t.Fatal(err)
	}

	// Both tasks of the combined check are published and gated at their heads.
	for id, head := range map[string]string{"g1/e": "he", "g2/a": "ha"} {
		if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/" + id, HeadSHA: head, GateSHA: head}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, id, store.TaskPublished)
	}
	if err := s.SetWait(ctx, "g1/e", store.Wait{Kind: store.WaitCombined, Tasks: []string{"g2/a"}, Head: "he", Base: "base1", Detail: "e.go"}); err != nil {
		t.Fatal(err)
	}
	return s
}

// rnxRunning is Options.Running of the dashboard over s: nowrun.Rows with the queued waits of s.
func rnxRunning(s *store.Store) func(context.Context) ([]nowrun.Row, error) {
	return func(ctx context.Context) ([]nowrun.Row, error) {
		return nowrun.Rows(ctx, s, nowrun.Options{QueuedWaits: func(ctx context.Context) (map[int64]string, error) {
			return s.QueuedCommandWaits(ctx, rnxMaxAgents, rnxMaxGates)
		}})
	}
}

func TestRunningNowPaneListsEverything(t *testing.T) {
	t.Parallel()
	s := rnxStore(t)
	want, err := rnxRunning(s)(context.Background())
	if err != nil {
		t.Fatalf("read the running rows: %v", err)
	}
	if len(want) != 7 {
		t.Fatalf("the store has %d running rows, want 5 under 2 headers: %+v", len(want), want)
	}

	f := NewFakeRunner()
	opts := dashOptions(t, s)
	opts.Runner = f
	opts.PollInterval = time.Millisecond
	opts.FullReadMin = time.Millisecond
	opts.NeedsRefresh = time.Millisecond
	opts.Running = rnxRunning(s)
	m := dashModel(t, opts, 300) // wide: at least sideBySideWidth columns, so each row fits its frame
	if got := len(m.snap.RunningNow); got != 7 {
		t.Fatalf("snapshot has %d Running now rows, want 5 under 2 headers: %+v", got, m.snap.RunningNow)
	}

	if got, wait := nowrun.Line(want[6], clock), "g1/e  until a combined check with g2/a passes (both change e.go)"; got != wait {
		t.Errorf("the wait row is %q, want %q", got, wait)
	}

	lines := dashLines(m)
	tasks := dashLineWith(lines, " Tasks · ")
	running := dashLineWith(lines, " Running now (5) ")
	if tasks < 0 || running != tasks {
		t.Fatalf("Tasks and Running now are not side by side on one line (tasks %d, running %d):\n%s", tasks, running, screen(m))
	}
	if strings.Index(lines[running], "Running now") <= strings.Index(lines[tasks], "Tasks") {
		t.Errorf("the Running now frame is not to the right of Tasks:\n%s", screen(m))
	}
	for _, r := range want {
		if line := nowrun.Line(r, clock); !strings.Contains(screen(m), line) {
			t.Errorf("the screen lacks the row %q:\n%s", line, screen(m))
		}
	}

	// Tab three times from Goals reaches Running now; two downs select the task rebase row, g1/d.
	press(m, "tab", "tab", "tab", "down", "down")
	if m.focus != paneRunning {
		t.Fatalf("focus = %d after tab, want Running now (%d)", m.focus, paneRunning)
	}
	if got := m.running.SelectedTask(); got != "g1/d" {
		t.Fatalf("the selected Running now row is task %q, want g1/d", got)
	}
	drain(m, press(m, "enter"))
	if m.overlay != overlayDetail {
		t.Fatalf("enter on the rebase row did not open the task detail (overlay = %d)", m.overlay)
	}
	if got := m.detail.SelectedTask(); got != "g1/d" {
		t.Errorf("the detail shows task %q, want g1/d", got)
	}
	if !slices.ContainsFunc(f.Calls(), func(c FakeCall) bool {
		return slices.Equal(c.Args, []string{"task", "show", "g1/d", "--json"})
	}) {
		t.Errorf("the runner did not read the detail of g1/d: calls = %v", f.Calls())
	}
}
