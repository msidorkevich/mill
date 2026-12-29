package tui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/store"
)

const tprDeadPID = 999999

// tprStore is a temporary store whose claim check reports tprDeadPID as dead.
func tprStore(t *testing.T) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now:        func() time.Time { return clock },
		ClaimAlive: func(c store.TaskClaim) (bool, error) { return c.PID != tprDeadPID, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func tprStart(t *testing.T, s *store.Store, pid int, text string, at time.Time) int64 {
	t.Helper()
	c := store.Claimer{Owner: "owner-" + text, PID: pid, Command: "plan", Executable: "mill"}
	id, err := s.StartPlanRun(context.Background(), c, "/repo", text, at)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// tprOpen opens the dashboard over st at clock and reads once.
func tprOpen(t *testing.T, st Store) *Model {
	t.Helper()
	opts := dashOptions(t, st)
	opts.Now = func() time.Time { return clock }
	m := New(opts)
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(m, clock)
	return m
}

// tprFailing is a Store whose PlanRuns read fails.
type tprFailing struct{ *store.Store }

func (tprFailing) PlanRuns(context.Context) ([]store.PlanRun, error) {
	return nil, errors.New("disk on fire")
}

func TestPlanningRunsLiveRunShowsTextPidAndAge(t *testing.T) {
	t.Parallel()
	s := tprStore(t)
	tprStart(t, s, os.Getpid(), "add a\nlogin page", clock.Add(-5*time.Minute))
	got := screen(tprOpen(t, s))
	want := `planning: "add a login page" (pid ` + strconv.Itoa(os.Getpid()) + `, started 5m ago)`
	if !strings.Contains(got, want) {
		t.Errorf("screen lacks %q:\n%s", want, got)
	}
}

func TestPlanningRunsDeadProcessIsNotShown(t *testing.T) {
	t.Parallel()
	s := tprStore(t)
	tprStart(t, s, tprDeadPID, "ghost goal", clock.Add(-time.Minute))
	if got := screen(tprOpen(t, s)); strings.Contains(got, "planning:") || strings.Contains(got, "ghost goal") {
		t.Errorf("dead planning run shown:\n%s", got)
	}
}

func TestPlanningRunsShownWithEmptyPaneText(t *testing.T) {
	t.Parallel()
	s := tprStore(t)
	tprStart(t, s, os.Getpid(), "first goal", clock.Add(-time.Minute))
	got := screen(tprOpen(t, s))
	for _, want := range []string{`planning: "first goal"`, goalsNoneText} {
		if !strings.Contains(got, want) {
			t.Errorf("screen lacks %q:\n%s", want, got)
		}
	}
	if strings.Index(got, "planning:") > strings.Index(got, goalsNoneText) {
		t.Errorf("planning line is not above the empty-pane text:\n%s", got)
	}
}

func TestPlanningRunsEndedRunDisappearsOnNextRead(t *testing.T) {
	t.Parallel()
	s := tprStore(t)
	id := tprStart(t, s, os.Getpid(), "short lived", clock.Add(-time.Minute))
	m := tprOpen(t, s)
	if got := screen(m); !strings.Contains(got, "short lived") {
		t.Fatalf("running plan not shown:\n%s", got)
	}
	if err := s.EndPlanRun(context.Background(), id, clock, ""); err != nil {
		t.Fatal(err)
	}
	asyncTick(m, clock.Add(time.Minute))
	if got := screen(m); strings.Contains(got, "short lived") {
		t.Errorf("ended plan still shown:\n%s", got)
	}
}

func TestPlanningRunsFailedReadShowsErrorLine(t *testing.T) {
	t.Parallel()
	s := tprStore(t)
	got := screen(tprOpen(t, tprFailing{s}))
	if want := "✗ reading planning runs failed: disk on fire"; !strings.Contains(got, want) {
		t.Errorf("screen lacks %q:\n%s", want, got)
	}
}
