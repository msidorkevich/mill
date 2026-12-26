package tui

import (
	"errors"
	"strings"
	"testing"
)

func staleScreen(t *testing.T, f func() (bool, error)) string {
	t.Helper()
	opts := dashOptions(t, seed(t))
	opts.BinaryStale = f
	return screen(dashModel(t, opts, 240))
}

func TestDashboardShowsStaleBinary(t *testing.T) {
	t.Parallel()
	got := staleScreen(t, func() (bool, error) { return true, nil })
	if want := "this dashboard runs an older mill than bin/mill; restart `mill tui`"; !strings.Contains(got, want) {
		t.Errorf("the header lacks %q:\n%s", want, got)
	}
}

func TestDashboardShowsNoStaleBinaryLineWhenCurrent(t *testing.T) {
	t.Parallel()
	got := staleScreen(t, func() (bool, error) { return false, nil })
	if strings.Contains(got, "older mill") || strings.Contains(got, "bin/mill") {
		t.Errorf("a current binary shows a stale line:\n%s", got)
	}
}

func TestDashboardShowsStaleBinaryCheckError(t *testing.T) {
	t.Parallel()
	got := staleScreen(t, func() (bool, error) { return false, errors.New("permission denied") })
	if want := "✗ checking bin/mill failed: permission denied"; !strings.Contains(got, want) {
		t.Errorf("the header lacks %q:\n%s", want, got)
	}
}
