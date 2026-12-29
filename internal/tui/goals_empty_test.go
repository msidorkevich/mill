package tui

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// gemStore opens a temporary store with open active goals and closed landed or dropped ones.
func gemStore(t *testing.T, open, closed int) *store.Store {
	t.Helper()
	ctx := context.Background()
	now := clock
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{Now: func() time.Time {
		now = now.Add(time.Second)
		return now
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	for i := 0; i < open+closed; i++ {
		g, err := st.CreateGoal(ctx, "goal", nil)
		if err != nil {
			t.Fatal(err)
		}
		if i < closed {
			status := store.GoalLanded
			if i%2 == 1 {
				status = store.GoalDropped
			}
			if err := st.SetGoalStatus(ctx, g.ID, status, "closed"); err != nil {
				t.Fatal(err)
			}
		}
	}
	return st
}

// gemModel returns a model over st with the first read settled and its screen.
func gemModel(t *testing.T, st Store, showClosed bool) (*Model, string) {
	t.Helper()
	m := New(Options{Store: st, Now: func() time.Time { return clock }, ShowClosed: showClosed})
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	asyncTick(m, clock)
	return m, screen(m)
}

func TestGoalsEmptyPaneSaysLoadingBeforeTheFirstRead(t *testing.T) {
	t.Parallel()
	s := &gatedStore{Store: gemStore(t, 0, 0)}
	s.gate, s.entered = make(chan struct{}), make(chan struct{}, 4)
	m := New(Options{Store: s, Now: func() time.Time { return clock }})
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	_, cmd := m.Update(tickMsg(clock))
	rest, _ := splitTick(t, cmd)
	if len(rest) != 1 {
		t.Fatalf("a tick returned %d read commands, want 1", len(rest))
	}
	done := make(chan tea.Msg, 1)
	go func() { done <- rest[0]() }()
	testenv.Receive(t, "the read reaching ListGoals", s.entered)

	got := screen(m)
	if !strings.Contains(got, "loading goals") || strings.Contains(got, "no goals yet") {
		t.Errorf("screen before the first read finished:\n%s", got)
	}

	// A second tick while the read is still blocked, with the help open so it redraws: the
	// snapshot handed to the panes is still unread.
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if !m.help {
		t.Fatal("? did not open the help")
	}
	_, cmd = m.Update(tickMsg(clock.Add(time.Second)))
	if rest, _ := splitTick(t, cmd); len(rest) != 0 {
		for _, c := range rest {
			m.Update(c())
		}
	}
	m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if m.help {
		t.Fatal("? did not close the help")
	}
	got = screen(m)
	if !strings.Contains(got, "loading goals") || strings.Contains(got, "no goals yet") {
		t.Errorf("screen after a redrawn tick during the first read:\n%s", got)
	}

	close(s.gate)
	_, cmd = m.Update(testenv.Receive(t, "the read's message", done))
	asyncSettle(m, cmd)
	got = screen(m)
	if !strings.Contains(got, "no goals yet: press n to plan one") || strings.Contains(got, "loading goals") {
		t.Errorf("screen after the first read:\n%s", got)
	}
}

func TestGoalsEmptyPaneNamesHiddenClosedGoals(t *testing.T) {
	t.Parallel()
	_, got := gemModel(t, gemStore(t, 0, 2), false)
	want := "no open goals: 2 closed goals are hidden; `mill tui --all` shows them; press n to plan one"
	if !strings.Contains(got, want) {
		t.Errorf("screen = \n%s\nwant %q", got, want)
	}
	if strings.Contains(got, "no goals yet") || strings.Contains(got, "loading goals") {
		t.Errorf("screen shows a wrong empty text:\n%s", got)
	}
}

func TestGoalsEmptyPaneListsClosedGoalsWithShowClosed(t *testing.T) {
	t.Parallel()
	m, got := gemModel(t, gemStore(t, 0, 2), true)
	if len(m.snap.Goals) != 2 {
		t.Fatalf("listed %d goals, want 2", len(m.snap.Goals))
	}
	for _, text := range []string{"no open goals", "no goals yet", "loading goals"} {
		if strings.Contains(got, text) {
			t.Errorf("screen shows %q with closed goals listed:\n%s", text, got)
		}
	}
}

func TestGoalsEmptyPaneKeepsNoGoalsYetForAnEmptyStore(t *testing.T) {
	t.Parallel()
	_, got := gemModel(t, gemStore(t, 0, 0), false)
	if !strings.Contains(got, "no goals yet: press n to plan one") {
		t.Errorf("screen of an empty store:\n%s", got)
	}
}

func TestGoalsEmptyPaneListsOpenGoalsWithoutTheHiddenNote(t *testing.T) {
	t.Parallel()
	m, got := gemModel(t, gemStore(t, 1, 1), false)
	if len(m.snap.Goals) != 1 || strings.Contains(got, "no open goals") {
		t.Errorf("goals = %d, screen:\n%s", len(m.snap.Goals), got)
	}
}
