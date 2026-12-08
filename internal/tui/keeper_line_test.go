package tui

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// tklFixture is a dashboard over a temporary store with goals g1 (tasks a, b, c) and g2 (task
// d), a clock reading now and a claim liveness check that reports the owners in dead as dead.
type tklFixture struct {
	s    *store.Store
	m    *Model
	now  time.Time
	dead map[string]bool
}

func tklSetup(t *testing.T) *tklFixture {
	t.Helper()
	ctx := context.Background()
	fx := &tklFixture{now: clock, dead: map[string]bool{}}
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return fx.now },
		ClaimAlive: func(c store.TaskClaim) (bool, error) { return !fx.dead[c.Owner], nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, p := range []plan.Plan{
		{Goal: "Keeper", Tasks: []taskspec.Spec{spec("a"), spec("b", "a"), spec("c")}},
		{Goal: "Other", Tasks: []taskspec.Spec{spec("d")}},
	} {
		g, err := s.CreateGoal(ctx, p.Goal, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
			t.Fatal(err)
		}
	}
	fx.s = s
	return fx
}

// tklOpen opens the dashboard over st (fx.s when nil) at fx.now with g1 shown in Tasks and
// Tasks focused.
func (fx *tklFixture) tklOpen(t *testing.T, st Store) *Model {
	t.Helper()
	if st == nil {
		st = fx.s
	}
	opts := dashOptions(t, st)
	opts.Now = func() time.Time { return fx.now }
	opts.NeedsRefresh = 30 * time.Second
	fx.m = New(opts)
	fx.m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	fx.m.Update(tickMsg(fx.now))
	press(fx.m, "down", "tab") // goals are newest first: select g1, then focus Tasks
	if fx.m.tasks.goal != "g1" {
		t.Fatalf("Tasks shows %q, want g1:\n%s", fx.m.tasks.goal, screen(fx.m))
	}
	return fx.m
}

// tklTick advances the clock by d and delivers a tick.
func (fx *tklFixture) tklTick(d time.Duration) {
	fx.now = fx.now.Add(d)
	fx.m.Update(tickMsg(fx.now))
}

// tklWatch starts a watch of goal owned by owner, started at at.
func (fx *tklFixture) tklWatch(t *testing.T, owner, goal string, at time.Time) int64 {
	t.Helper()
	c := store.Claimer{Owner: owner, PID: 4242, Command: "keep", Executable: "mill"}
	id, err := fx.s.StartKeeperWatch(context.Background(), c, "/repo", goal, at)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// tklPublish sets task id published.
func (fx *tklFixture) tklPublish(t *testing.T, id string) {
	t.Helper()
	storetest.SetStatus(t, fx.s, id, store.TaskPublished)
}

// tklLine returns the Tasks pane's keeper line, or "" when there is none.
func tklLine(m *Model) string {
	lines := dashLines(m)
	if i := dashLineWith(lines, "keeper"); i >= 0 {
		return lines[i]
	}
	return ""
}

func tklWant(t *testing.T, m *Model, want string) {
	t.Helper()
	if l := tklLine(m); !strings.Contains(l, want) {
		t.Errorf("keeper line = %q, want %q in it:\n%s", l, want, screen(m))
	}
}

func TestKeeperLineLiveIdleWatchShowsLastPassAndNext(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	ctx := context.Background()
	id := fx.tklWatch(t, "w1", "g1", clock.Add(-10*time.Minute))
	if err := fx.s.KeeperPassStarted(ctx, id, clock.Add(-50*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.KeeperPassEnded(ctx, id, clock.Add(-40*time.Second), []string{"checked merges"}, "", clock.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "keeper: checked merges 40s ago, next pass in 4m")
	if l := tklLine(m); strings.Contains(l, "⚠") {
		t.Errorf("live idle keeper line = %q, want no warning", l)
	}
	fx.tklTick(5 * time.Minute) // next_pass_at has passed
	tklWant(t, m, "keeper: checked merges 5m40s ago, next pass due")
}

func TestKeeperLineFirstPassStarting(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	fx.tklWatch(t, "w1", "g1", clock.Add(-time.Second))
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "keeper: watching, first pass starting")
}

func TestKeeperLinePassRunningShowsElapsed(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	id := fx.tklWatch(t, "w1", "g1", clock.Add(-10*time.Minute))
	if err := fx.s.KeeperPassStarted(context.Background(), id, clock.Add(-30*time.Second)); err != nil {
		t.Fatal(err)
	}
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "keeper: pass running 30s")
	fx.tklTick(15 * time.Second)
	tklWant(t, m, "keeper: pass running 45s")
}

func TestKeeperLinePublishedWithoutWatchWarns(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	fx.tklPublish(t, "g1/a")
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "⚠ keeper: no watch running; press k to start one")
}

func TestKeeperLinePublishedWithDeadWatchWarnsWithLastPass(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	ctx := context.Background()
	fx.tklPublish(t, "g1/a")
	id := fx.tklWatch(t, "w1", "g1", clock.Add(-3*time.Hour))
	if err := fx.s.KeeperPassEnded(ctx, id, clock.Add(-2*time.Hour), []string{"checked merges"}, "", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := fx.s.StopKeeperWatch(ctx, id, clock.Add(-2*time.Hour), "interrupted"); err != nil {
		t.Fatal(err)
	}
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "⚠ keeper: no watch running (last pass 2h ago); press k to start one")
}

func TestKeeperLineFailedPassWarnsWithError(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		dead bool
		want string
	}{
		"live":    {false, "⚠ keeper: last pass failed: fetch origin: timeout; press k to restart it"},
		"stopped": {true, "⚠ keeper: last pass failed: fetch origin: timeout; press k to start a watch"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			fx := tklSetup(t)
			id := fx.tklWatch(t, "w1", "g1", clock.Add(-10*time.Minute))
			if err := fx.s.KeeperPassEnded(context.Background(), id, clock.Add(-time.Minute), nil, "fetch origin: timeout", clock.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			fx.dead["w1"] = tc.dead
			m := fx.tklOpen(t, nil)
			tklWant(t, m, tc.want)
		})
	}
}

func TestKeeperLineHiddenWithoutWatchOrPublishedTasks(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	fx.tklPublish(t, "g2/d")                            // another goal's published task
	fx.tklWatch(t, "w1", "g2", clock.Add(-time.Minute)) // another goal's watch
	m := fx.tklOpen(t, nil)
	if l := tklLine(m); l != "" {
		t.Errorf("g1 shows keeper line %q, want none:\n%s", l, screen(m))
	}
	press(m, "shift+tab", "up") // Goals: select g2
	if m.tasks.goal != "g2" {
		t.Fatalf("Tasks shows %q, want g2", m.tasks.goal)
	}
	tklWant(t, m, "keeper: watching, first pass starting")
}

// tklSelections presses keys on m's Tasks pane and records the selected task and whether the
// combined row is selected after each.
func tklSelections(m *Model, keys []string) []string {
	var out []string
	for _, k := range keys {
		press(m, k)
		sel := m.tasks.SelectedTask()
		if m.tasks.combinedSelected() {
			sel += "+combined"
		}
		out = append(out, sel)
	}
	return out
}

func TestKeeperLineLeavesSelectionUnchanged(t *testing.T) {
	t.Parallel()
	keys := []string{"up", "down", "down", "down", "down", "up", "up", "up", "up"}
	var got [2][]string
	for i, withLine := range []bool{false, true} {
		fx := tklSetup(t)
		if withLine {
			fx.tklPublish(t, "g1/c")
		}
		tcrClaim(t, fx.s, "keep", "g1/a", "keep: combined check")
		tcrStart(t, fx.s, t.TempDir(), clock.Add(-5*time.Minute), 1, clock.Add(-time.Minute))
		m := fx.tklOpen(t, nil)
		if withLine == (tklLine(m) == "") {
			t.Fatalf("keeper line shown = %v, want %v:\n%s", tklLine(m) != "", withLine, screen(m))
		}
		if tcrRow(m) == "" {
			t.Fatalf("no combined row:\n%s", screen(m))
		}
		if !m.tasks.combinedSelected() || m.tasks.SelectedTask() != "" {
			t.Errorf("first selection: combined %v, task %q; want the combined row", m.tasks.combinedSelected(), m.tasks.SelectedTask())
		}
		got[i] = tklSelections(m, keys)
		if withLine {
			lines := dashLines(m)
			k, c := dashLineWith(lines, "keeper"), dashLineWith(lines, "combined check  ")
			if k < 0 || c != k+1 {
				t.Errorf("keeper line at %d, combined row at %d; want the keeper line right above it:\n%s", k, c, screen(m))
			}
			if strings.Contains(lines[k], markSelected) {
				t.Errorf("keeper line %q carries the selection mark", lines[k])
			}
		}
	}
	if !slices.Equal(got[0], got[1]) {
		t.Errorf("selections with the keeper line = %q, without = %q", got[1], got[0])
	}
	if !slices.Contains(got[1], "g1/a") || !slices.Contains(got[1], "+combined") {
		t.Errorf("selections = %q, want both tasks and the combined row", got[1])
	}
}

func TestKeeperLineDeadWatchShownStoppedAfterNeedsRefresh(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	ctx := context.Background()
	fx.tklPublish(t, "g1/a")
	id := fx.tklWatch(t, "w1", "g1", clock.Add(-10*time.Minute))
	if err := fx.s.KeeperPassEnded(ctx, id, clock.Add(-40*time.Second), []string{"checked merges"}, "", clock.Add(4*time.Minute)); err != nil {
		t.Fatal(err)
	}
	m := fx.tklOpen(t, nil)
	tklWant(t, m, "keeper: checked merges 40s ago")
	tok, err := fx.s.ChangeToken(ctx)
	if err != nil {
		t.Fatal(err)
	}
	fx.dead["w1"] = true // the watch's process dies; nothing writes the store
	fx.tklTick(time.Second)
	tklWant(t, m, "keeper: checked merges 41s ago") // not yet read again
	fx.tklTick(30 * time.Second)
	tklWant(t, m, "⚠ keeper: no watch running (last pass 1m11s ago); press k to start one")
	if after, err := fx.s.ChangeToken(ctx); err != nil || after != tok {
		t.Errorf("change token moved from %d to %d (%v): the TUI wrote the store", tok, after, err)
	}
}

// tklFailingStore fails every KeeperWatches call.
type tklFailingStore struct{ *store.Store }

func (tklFailingStore) KeeperWatches(context.Context) ([]store.KeeperWatch, error) {
	return nil, errors.New("database is locked")
}

func TestKeeperLineShowsReadError(t *testing.T) {
	t.Parallel()
	fx := tklSetup(t)
	m := fx.tklOpen(t, tklFailingStore{fx.s})
	tklWant(t, m, "✗ reading keeper watches failed: database is locked")
	if v := screen(m); !strings.Contains(v, "g1/a") && !strings.Contains(v, " a ") {
		t.Errorf("a keeper read error hides the tasks:\n%s", v)
	}
}
