package cli

import (
	"bytes"
	"context"
	"path/filepath"
	"strings"
	"testing"
)

// bareEnv is an Env for running mill with no arguments in dir: its home and store live in
// temporary directories and the terminal check is injected.
func bareEnv(t *testing.T, dir string, terminal bool, out, errb *bytes.Buffer) Env {
	t.Helper()
	home := t.TempDir()
	return Env{
		Stdout:    out,
		Stderr:    errb,
		Dir:       dir,
		Home:      home,
		StorePath: filepath.Join(home, "mill.db"),
		Terminal:  func() bool { return terminal },
	}
}

func TestBareMillWithoutTerminalPrintsUsage(t *testing.T) {
	dir := t.TempDir()
	var out, errb bytes.Buffer
	code := Run(context.Background(), bareEnv(t, dir, false, &out, &errb), nil)
	if code != ExitUsage {
		t.Fatalf("exit code = %d, want %d (ExitUsage)", code, ExitUsage)
	}
	if !strings.HasPrefix(errb.String(), "Usage: mill <command> [flags]") {
		t.Fatalf("stderr does not start with the usage text:\n%s", errb.String())
	}
	if out.Len() != 0 {
		t.Fatalf("stdout = %q, want empty", out.String())
	}
}

func TestBareMillOnTerminalBehavesLikeTUI(t *testing.T) {
	// Outside a mill repository the tui command fails before any program starts, so both
	// forms must fail the same way without opening a terminal.
	dir := t.TempDir()

	var tuiOut, tuiErr bytes.Buffer
	tuiCode := Run(context.Background(), bareEnv(t, dir, true, &tuiOut, &tuiErr), []string{"tui"})

	var bareOut, bareErr bytes.Buffer
	bareCode := Run(context.Background(), bareEnv(t, dir, true, &bareOut, &bareErr), nil)

	if bareCode != tuiCode {
		t.Fatalf("bare mill exit code = %d, `mill tui` exit code = %d; want equal", bareCode, tuiCode)
	}
	if bareErr.String() != tuiErr.String() {
		t.Fatalf("bare mill stderr = %q, `mill tui` stderr = %q; want equal", bareErr.String(), tuiErr.String())
	}
	if bareOut.String() != tuiOut.String() {
		t.Fatalf("bare mill stdout = %q, `mill tui` stdout = %q; want equal", bareOut.String(), tuiOut.String())
	}
	if strings.Contains(bareErr.String(), "Usage: mill") || strings.Contains(bareOut.String(), "Usage: mill") {
		t.Fatalf("bare mill on a terminal printed usage:\nstdout: %s\nstderr: %s", bareOut.String(), bareErr.String())
	}
	if !strings.HasPrefix(bareErr.String(), "mill tui:") {
		t.Fatalf("bare mill stderr = %q, want the mill tui error", bareErr.String())
	}
}
