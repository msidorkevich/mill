package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/store"
)

// gphWant checks that the tree row of g1/b shows phase as its status and its activity step,
// and that the stored phase is still waiting for gate. It returns the row.
func gphWant(t *testing.T, s *store.Store, m *Model, phase string) string {
	t.Helper()
	asyncTick(m, clock)
	lines := dashLines(m)
	row := dashLineWith(lines, " b ", "running ("+phase+")", "▸ "+phase+" 0m00s")
	if row < 0 {
		t.Fatalf("no row of g1/b with phase and step %q:\n%s", phase, screen(m))
	}
	tk, err := s.GetTask(context.Background(), "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Phase != store.PhaseGateWait {
		t.Errorf("stored phase = %q, want it left at %q", tk.Phase, store.PhaseGateWait)
	}
	return lines[row]
}

func TestGatePhaseInTreeAndStepFollowsTheGateCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := seed(t)
	id, err := s.StartAttempt(ctx, "g1/b", 1, "implementer")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.FinishAttempt(ctx, id, "done", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := s.SetTaskStatus(ctx, "g1/b", store.TaskRunning, store.PhaseGateWait, ""); err != nil {
		t.Fatal(err)
	}
	opts := dashOptions(t, s)
	dir := filepath.Join(opts.Paths.Runs, "g1/b", "a1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "gate-0.log"), []byte("ok  ./pkg\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	m := New(opts)
	m.Update(tea.WindowSizeMsg{Width: 400, Height: 50})
	asyncTick(m, clock)
	press(m, "down") // g1

	gphWant(t, s, m, store.PhaseGateWait) // nothing queued yet
	if _, _, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: "g1/b"}, clock); err != nil {
		t.Fatal(err)
	}
	if row := gphWant(t, s, m, store.PhaseGateWait); strings.Contains(row, "ok  ./pkg") {
		t.Errorf("row of a queued gate shows a gate log: %q", row)
	}
	if _, ok, err := s.ClaimCommand(ctx, store.NewClaimer("run"), clock, store.ClaimFilter{Kinds: []string{store.CommandGate}}); err != nil || !ok {
		t.Fatalf("claim the gate command: %v, %v", ok, err)
	}
	if row := gphWant(t, s, m, store.PhaseGate); !strings.Contains(row, "ok  ./pkg") {
		t.Errorf("row of a running gate lacks its log's last line: %q", row)
	}
}
