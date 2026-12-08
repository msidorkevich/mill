package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// tcrStore is a temporary store with goals g1 (tasks a, b, c) and g2 (task d). Its clock reads
// *now, and every claim's process counts as alive except those of the command "dead".
func tcrStore(t *testing.T, now *time.Time) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return *now },
		ClaimAlive: func(c store.TaskClaim) (bool, error) { return c.Command != "dead", nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, p := range []plan.Plan{
		{Goal: "Combined", Tasks: []taskspec.Spec{spec("a"), spec("b"), spec("c")}},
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
	return s
}

// tcrEvent appends a combined-* event.
func tcrEvent(t *testing.T, s *store.Store, kind string, data map[string]any) {
	t.Helper()
	if _, err := s.AppendEvent(context.Background(), kind, "", "", data); err != nil {
		t.Fatal(err)
	}
}

// tcrStart records the start of a combined check over g1's three tasks with log dir dir, at
// started, and its first probes up to probe, the last started at probeAt.
func tcrStart(t *testing.T, s *store.Store, dir string, started time.Time, probe int, probeAt time.Time) {
	t.Helper()
	tcrEvent(t, s, "combined-started", map[string]any{
		"tasks": []string{"g1/a", "g1/b", "g1/c"}, "goals": []string{"g1"}, "branch_count": 3,
		"base": "abc", "log_dir": dir, "started_at": started})
	for p := 1; p <= probe; p++ {
		tcrEvent(t, s, "combined-probe", map[string]any{
			"probe": p, "branch_count": 3, "started_at": probeAt, "log_dir": dir})
	}
}

// tcrClaim claims task id for command with activity.
func tcrClaim(t *testing.T, s *store.Store, command, id, activity string) {
	t.Helper()
	ctx := context.Background()
	c := store.NewClaimer(command)
	if err := s.ClaimTasks(ctx, c, []string{id}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetClaimActivity(ctx, c, id, activity); err != nil {
		t.Fatal(err)
	}
}

// tcrModel renders the dashboard over s at now with g1 shown in Tasks and Tasks focused.
func tcrModel(t *testing.T, s *store.Store, now time.Time) *Model {
	t.Helper()
	opts := dashOptions(t, s)
	opts.Now = func() time.Time { return now }
	m := New(opts)
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	m.Update(tickMsg(now))
	press(m, "down", "tab") // goals are newest first: select g1, then focus Tasks
	if m.tasks.goal != "g1" {
		t.Fatalf("Tasks shows %q, want g1:\n%s", m.tasks.goal, screen(m))
	}
	return m
}

// tcrRow returns the Tasks pane's combined check line, or "" when there is none.
func tcrRow(m *Model) string {
	lines := dashLines(m)
	if i := dashLineWith(lines, "combined check  "); i >= 0 {
		return lines[i]
	}
	return ""
}

func TestCombinedRowShowsRunningProbeAndElapsed(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcrStore(t, &now)
	tcrClaim(t, s, "keep", "g1/a", "keep: combined check")
	tcrStart(t, s, t.TempDir(), clock.Add(-5*time.Minute), 2, clock.Add(-90*time.Second))
	m := tcrModel(t, s, clock)
	row := tcrRow(m)
	for _, want := range []string{"3 branches", "probe 2", "1m30s"} {
		if !strings.Contains(row, want) {
			t.Errorf("combined row = %q, want %q in it:\n%s", row, want, screen(m))
		}
	}
	if m.tasks.SelectedTask() != "" {
		t.Errorf("SelectedTask on the combined row = %q, want \"\"", m.tasks.SelectedTask())
	}
	press(m, "down")
	if got := m.tasks.SelectedTask(); got == "" {
		t.Errorf("down from the combined row selects no task")
	}
	press(m, "up")
	if !strings.HasPrefix(strings.TrimLeft(tcrRow(m), "│ "), markSelected) {
		t.Errorf("up does not select the combined row again: %q", tcrRow(m))
	}
}

func TestCombinedRowShowsResults(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		kind string
		data map[string]any
		want []string
	}{
		"red": {"combined-checked", map[string]any{"branches": []string{"g1/a", "g1/b", "g1/c"}, "result": "red",
			"verdict": "pair", "culprit": "g1/c", "partner": "g1/a"}, []string{"3 branches", "red: g1/c (with g1/a)"}},
		"green": {"combined-checked", map[string]any{"branches": []string{"g1/a", "g1/b", "g1/c"}, "result": "green",
			"verdict": "green"}, []string{"3 branches", "green"}},
		"stopped": {"combined-stopped", map[string]any{"reason": "stopped: g1/b merged during the check"},
			[]string{"3 branches", "stopped"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			now := clock
			s := tcrStore(t, &now)
			dir := t.TempDir()
			tcrStart(t, s, dir, clock.Add(-5*time.Minute), 2, clock.Add(-90*time.Second))
			tc.data["log_dir"] = dir
			tcrEvent(t, s, tc.kind, tc.data)
			m := tcrModel(t, s, clock)
			row := tcrRow(m)
			for _, want := range tc.want {
				if !strings.Contains(row, want) {
					t.Errorf("combined row = %q, want %q in it:\n%s", row, want, screen(m))
				}
			}
			if strings.Contains(row, "probe") {
				t.Errorf("finished combined row = %q, want no probe", row)
			}
		})
	}
}

func TestCombinedRowNotRunningWithoutLiveClaim(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcrStore(t, &now)
	tcrClaim(t, s, "dead", "g1/a", "keep: combined check")
	tcrClaim(t, s, "keep", "g1/b", "keep: restack")
	tcrStart(t, s, t.TempDir(), clock.Add(-5*time.Minute), 2, clock.Add(-90*time.Second))
	m := tcrModel(t, s, clock)
	if row := tcrRow(m); strings.Contains(row, "probe") {
		t.Errorf("combined row = %q, want no running check without a live claim", row)
	}
}

func TestCombinedRowNotShownForOtherGoal(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcrStore(t, &now)
	tcrClaim(t, s, "keep", "g1/a", "keep: combined check")
	tcrStart(t, s, t.TempDir(), clock.Add(-5*time.Minute), 2, clock.Add(-90*time.Second))
	m := tcrModel(t, s, clock)
	if tcrRow(m) == "" {
		t.Fatalf("no combined row for g1:\n%s", screen(m))
	}
	press(m, "shift+tab", "up") // Goals: select g2
	if m.tasks.goal != "g2" {
		t.Fatalf("Tasks shows %q, want g2", m.tasks.goal)
	}
	if row := tcrRow(m); row != "" {
		t.Errorf("g2's Tasks pane shows the combined row %q:\n%s", row, screen(m))
	}
}

func TestCombinedRowGateLogKey(t *testing.T) {
	t.Parallel()
	now := clock
	s := tcrStore(t, &now)
	dir := t.TempDir()
	for i, p := range []string{"probe-1", "probe-2"} {
		if err := os.MkdirAll(filepath.Join(dir, p), 0o755); err != nil {
			t.Fatal(err)
		}
		f := filepath.Join(dir, p, "gate-0.log")
		if err := os.WriteFile(f, []byte("log of "+p+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		at := clock.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(f, at, at); err != nil {
			t.Fatal(err)
		}
	}
	tcrClaim(t, s, "keep", "g1/a", "keep: combined check")
	tcrStart(t, s, dir, clock.Add(-5*time.Minute), 2, clock.Add(-90*time.Second))
	m := tcrModel(t, s, clock)
	press(m, "g")
	out := screen(m)
	if !strings.Contains(out, "log of probe-2") || strings.Contains(out, "log of probe-1") {
		t.Errorf("g on the combined row does not show the newest gate log:\n%s", out)
	}
	if !strings.Contains(out, filepath.Join(dir, "probe-2", "gate-0.log")) {
		t.Errorf("the gate log overlay does not name its file:\n%s", out)
	}
	press(m, "esc", "down", "g")
	if m.overlay != overlayNone {
		t.Errorf("g on a task row opened overlay %d", m.overlay)
	}
	if !strings.Contains(m.status, "gate log") || !strings.Contains(m.status, "combined check row") {
		t.Errorf("status = %q, want the refusal's reason", m.status)
	}
	if !strings.Contains(screen(m), "✗ gate log") {
		t.Errorf("the status line does not show the refusal:\n%s", screen(m))
	}
}

func TestCombinedRowKeyHelpListsGateLog(t *testing.T) {
	t.Parallel()
	now := clock
	m := tcrModel(t, tcrStore(t, &now), clock)
	press(m, "?")
	if !strings.Contains(screen(m), "    g                on the combined check row") {
		t.Errorf("help does not list g:\n%s", screen(m))
	}
}
