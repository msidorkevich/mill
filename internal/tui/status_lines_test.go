package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// tslMove claims task id for command and records phase as the step of its move.
func tslMove(t *testing.T, s *store.Store, command, id, phase, logDir string) {
	t.Helper()
	tcaClaim(t, s, command, id, command+": moving")
	if err := s.SetMovePhase(context.Background(), id, phase, logDir); err != nil {
		t.Fatal(err)
	}
}

// tslGateLog writes a gate log in a new directory and returns the directory and the log.
func tslGateLog(t *testing.T) (dir, log string) {
	t.Helper()
	dir = t.TempDir()
	log = filepath.Join(dir, "gate-1.log")
	if err := os.WriteFile(log, []byte("start\nok  ./pkg\n\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir, log
}

// tslModel renders the dashboard over s, wide enough for a row with a log path.
func tslModel(t *testing.T, s Store) *Model {
	t.Helper()
	m := New(dashOptions(t, s))
	m.Update(tea.WindowSizeMsg{Width: 400, Height: 50})
	asyncTick(m, clock)
	return m
}

// tslRow returns the Tasks pane's line of label.
func tslRow(t *testing.T, m *Model, label string) string {
	t.Helper()
	lines := dashLines(m)
	i := dashLineWith(lines, "$0.00", " "+label+" ")
	if i < 0 {
		t.Fatalf("no row for %s:\n%s", label, screen(m))
	}
	return lines[i]
}

// tslDetail renders the detail of task id at width.
func tslDetail(t *testing.T, m *Model, id string, width int) string {
	t.Helper()
	m.detail.task = id
	m.detail.data = &detailMsg{task: id, show: taskShow{Task: store.Task{Status: store.TaskBlocked, Reason: "old block reason"}}}
	return ansiRE.ReplaceAllString(m.detail.View(width, 60), "")
}

func TestTasksPaneShowsMovePhaseOfBlockedTask(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcaStore(t, &now)
	tcaClaim(t, s, "other", "g1/b", "other: busy")
	other := tslRow(t, tslModel(t, s), "b")
	storetest.SetStatus(t, s, "g1/a", store.TaskBlocked)
	tslMove(t, s, "sync", "g1/a", store.MovePhaseResolving([]string{"a.go"}), "")
	m := tslModel(t, s)
	if row := tslRow(t, m, "a"); !strings.Contains(row, "▸ resolving conflicts in a.go 0m00s") || strings.Contains(row, "sync: moving") {
		t.Errorf("row = %q, want the move phase", row)
	}
	if row := tslRow(t, m, "b"); row != other {
		t.Errorf("row of the other task = %q, want %q", row, other)
	}
	out := tslDetail(t, m, "g1/a", 100)
	if !strings.Contains(out, "now: resolving conflicts in a.go") || strings.Contains(out, "old block reason") {
		t.Errorf("detail:\n%s", out)
	}
}

func TestMovePhaseGatingShowsNewestGateLog(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcaStore(t, &now)
	dir, log := tslGateLog(t)
	storetest.SetStatus(t, s, "g1/a", store.TaskVerified)
	tslMove(t, s, "sync", "g1/a", store.MovePhaseGating, dir)
	m := tslModel(t, s)
	want := "▸ gating after rebase 0m00s · ok  ./pkg (" + log + ")"
	if row := tslRow(t, m, "a"); !strings.Contains(row, want) {
		t.Errorf("row = %q, want %q", row, want)
	}
	out := tslDetail(t, m, "g1/a", 400)
	if !strings.Contains(out, "now: gating after rebase") || !strings.Contains(out, "ok  ./pkg ("+log+")") {
		t.Errorf("detail:\n%s", out)
	}
}

func TestMovePhaseReplacesGateWaitAndAttemptSteps(t *testing.T) {
	t.Parallel()
	dir, log := tslGateLog(t)
	claims := map[string]store.TaskClaim{
		"g1/a": {MovePhase: store.MovePhaseGating, MoveLogDir: dir},
		"g1/b": {MovePhase: store.MovePhaseWaitingForSlot},
		"g1/c": {MovePhase: store.MovePhaseVerifying},
	}
	got := activities(dashOptions(t, nil).Paths,
		[]store.Attempt{{TaskID: "g1/c", N: 2, Role: "verifier", StartedAt: clock}},
		[]store.RunningStage{
			{TaskID: "g1/a", N: 1, Phase: store.PhaseGateWait, Since: clock},
			{TaskID: "g1/b", N: 1, Phase: store.PhaseGate, Since: clock.Add(time.Second)},
		}, claims, nil)
	for id, want := range map[string]activity{
		"g1/a": {N: 1, Step: store.MovePhaseGating, Since: clock, Detail: "ok  ./pkg (" + log + ")"},
		"g1/b": {N: 1, Step: store.MovePhaseWaitingForSlot, Since: clock.Add(time.Second)},
		"g1/c": {N: 2, Step: store.MovePhaseVerifying, Since: clock, Detail: "-"},
	} {
		if got[id] != want {
			t.Errorf("activity of %s = %+v, want %+v", id, got[id], want)
		}
	}
}

func TestTasksPaneShowsRepublishingOfPublishedTask(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcaStore(t, &now)
	tslMove(t, s, "keep", "g1/b", store.MovePhaseRepublishing, "")
	if row := tslRow(t, tslModel(t, s), "b"); !strings.Contains(row, "published") || !strings.Contains(row, "▸ re-publishing") {
		t.Errorf("row = %q, want the status and re-publishing", row)
	}
}

func TestPendingTaskShowsWaitReason(t *testing.T) {
	t.Parallel()
	s := wrdStore(t)
	const reason = "waits for a free worker slot because every one of the configured slots is taken; the-end"
	if err := s.SetWaitReason(context.Background(), "g1/a", reason); err != nil {
		t.Fatal(err)
	}
	m := tslModel(t, s)
	row := tslRow(t, m, "a")
	if !strings.Contains(row, "· waits for a free worker slot because every one of the configured slots is taken") || strings.Contains(row, "the-end") {
		t.Errorf("row = %q, want the short waiting reason", row)
	}
	// Narrower than the reason: the detail wraps it instead of cutting it.
	out := strings.Join(strings.Fields(tslDetail(t, m, "g1/a", 30)), " ")
	if !strings.Contains(out, "waiting: "+reason) {
		t.Errorf("detail lacks the full reason:\n%s", out)
	}
}
