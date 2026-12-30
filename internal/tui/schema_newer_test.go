package tui

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// countingStore counts every read the dashboard makes of the store.
type countingStore struct {
	Store
	reads atomic.Int64
}

func (c *countingStore) ChangeToken(ctx context.Context) (int64, error) {
	c.reads.Add(1)
	return c.Store.ChangeToken(ctx)
}

func (c *countingStore) ListGoals(ctx context.Context) ([]store.Goal, error) {
	c.reads.Add(1)
	return c.Store.ListGoals(ctx)
}

func schemaModel(t *testing.T, s Store, check func(context.Context) error) *Model {
	t.Helper()
	m := New(Options{
		Store:        s,
		Paths:        project.PathsAt(t.TempDir()),
		Runner:       NewFakeRunner(),
		Now:          func() time.Time { return clock },
		Getenv:       func(string) string { return "" },
		LookPath:     func(string) (string, error) { return "", errors.New("not found") },
		PollInterval: time.Millisecond,
		FullReadMin:  time.Millisecond,
		NeedsRefresh: time.Millisecond,
		SchemaCheck:  check,
	})
	m.Update(tea.WindowSizeMsg{Width: 240, Height: 50})
	return m
}

func isQuit(cmd tea.Cmd) bool {
	if cmd == nil {
		return false
	}
	_, ok := cmd().(tea.QuitMsg)
	return ok
}

func TestDashboardStopsOnNewerSchema(t *testing.T) {
	t.Parallel()
	cs := &countingStore{Store: seed(t)}
	newer := &store.SchemaNewerError{DB: 9, Known: 3}
	m := schemaModel(t, cs, func(context.Context) error { return newer })
	_, cmd := m.Update(tickMsg(clock))
	if !isQuit(cmd) {
		t.Fatalf("the tick returned %v, want the quit command", cmd)
	}
	if got := screen(m); !strings.Contains(got, newer.Error()) {
		t.Errorf("the view lacks the restart message %q:\n%s", newer.Error(), got)
	}
	if !errors.Is(m.Fatal(), store.ErrSchemaNewer) {
		t.Errorf("Fatal() = %v, want a schema-newer error", m.Fatal())
	}
	if n := cs.reads.Load(); n != 0 {
		t.Errorf("the store was read %d times, want 0", n)
	}
}

func TestDashboardKeepsRunningOnSchemaReadError(t *testing.T) {
	t.Parallel()
	cs := &countingStore{Store: seed(t)}
	var fail atomic.Bool
	fail.Store(true)
	m := schemaModel(t, cs, func(context.Context) error {
		if fail.Load() {
			return errors.New("read the schema version of the mill database: disk I/O error")
		}
		return nil
	})
	_, cmd := m.Update(tickMsg(clock))
	if isQuit(cmd) || m.Fatal() != nil {
		t.Fatalf("a non-newer schema error stopped the dashboard (fatal %v)", m.Fatal())
	}
	if got := screen(m); !strings.Contains(got, "disk I/O error") {
		t.Errorf("the view lacks the read error:\n%s", got)
	}
	if n := cs.reads.Load(); n != 0 {
		t.Errorf("the store was read %d times while the check failed, want 0", n)
	}
	// Once the check passes, the dashboard reads again and the error clears.
	fail.Store(false)
	asyncTick(m, clock)
	if got := screen(m); strings.Contains(got, "disk I/O error") || !strings.Contains(got, "Build the widget") {
		t.Errorf("the dashboard did not recover:\n%s", got)
	}
}
