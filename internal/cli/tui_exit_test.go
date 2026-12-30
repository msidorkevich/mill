package cli

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/tui"
)

// tuiExitModel is a dashboard over a temporary store whose schema check returns check.
func tuiExitModel(t *testing.T, check func(context.Context) error) *tui.Model {
	t.Helper()
	root := t.TempDir()
	s, err := store.Open(context.Background(), filepath.Join(root, "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return tui.New(tui.Options{
		Store: s, Paths: project.PathsAt(root), Runner: tui.NewFakeRunner(),
		Getenv:       func(string) string { return "" },
		LookPath:     func(string) (string, error) { return "", errors.New("not found") },
		PollInterval: time.Millisecond,
		FullReadMin:  time.Millisecond,
		NeedsRefresh: time.Millisecond,
		SchemaCheck:  check,
	})
}

func TestTUIExitsWithSchemaNewerWhenDashboardStopsOnNewerSchema(t *testing.T) {
	t.Parallel()
	newer := &store.SchemaNewerError{DB: 9, Known: 3}
	m := tuiExitModel(t, func(context.Context) error { return newer })
	// One tick: the schema check fails with a newer schema and the dashboard stops.
	final, _ := m.Update(m.Init()())
	if !errors.Is(m.Fatal(), store.ErrSchemaNewer) {
		t.Fatalf("Fatal() = %v after a tick, want a schema-newer error", m.Fatal())
	}
	var stderr bytes.Buffer
	if code := tuiExitCode(final, nil, &stderr); code != ExitSchemaNewer {
		t.Errorf("tuiExitCode = %d, want ExitSchemaNewer (%d)", code, ExitSchemaNewer)
	}
	if want := "mill tui: " + newer.Error() + "\n"; stderr.String() != want {
		t.Errorf("stderr = %q, want %q", stderr.String(), want)
	}
}

func TestTUIExitsOKWhenDashboardEndsWithoutFatalError(t *testing.T) {
	t.Parallel()
	m := tuiExitModel(t, func(context.Context) error { return nil })
	var stderr bytes.Buffer
	if code := tuiExitCode(m, nil, &stderr); code != ExitOK {
		t.Errorf("tuiExitCode = %d, want ExitOK", code)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want nothing", stderr.String())
	}
}

func TestTUIExitsWithErrorWhenProgramFails(t *testing.T) {
	t.Parallel()
	var stderr bytes.Buffer
	if code := tuiExitCode(nil, errors.New("open the terminal: no tty"), &stderr); code != ExitError {
		t.Errorf("tuiExitCode = %d, want ExitError", code)
	}
	if want := "mill tui: the terminal UI stopped: open the terminal: no tty\n"; stderr.String() != want {
		t.Errorf("stderr = %q, want %q", stderr.String(), want)
	}
}
