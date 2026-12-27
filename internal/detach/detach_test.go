//go:build darwin || linux

package detach

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestDetachRunsCommandWithOriginAndLogOutput(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), "logs", "detached.log") // the parent does not exist yet
	pid, err := Start("/bin/sh", t.TempDir(), []string{"-c", "echo hi; echo $MILL_ORIGIN"}, logPath, store.OpOriginAuto)
	if err != nil {
		t.Fatal(err)
	}
	if pid <= 0 {
		t.Errorf("pid = %d, want the started process's id", pid)
	}

	var log string
	testenv.Eventually(t, "the detached command's output in its log", func() bool {
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("Start returned without creating the log: %v", err)
		}
		log = string(b)
		return strings.Contains(log, "hi\n") && strings.Contains(log, store.OpOriginAuto+"\n")
	})
}

// detachSessionMarker is the argument that makes the test binary, started as the detached
// command, print its session id instead of running tests.
const detachSessionMarker = "detach-report-session"

// TestDetachReportSessionHelper is the detached command of TestDetachStartsOwnSession. Run as
// a test it does nothing; started with detachSessionMarker it prints its session id and exits.
func TestDetachReportSessionHelper(t *testing.T) {
	if !slices.Contains(os.Args, detachSessionMarker) {
		t.Skip("only runs as the detached command of TestDetachStartsOwnSession")
	}
	sid, err := getsid(0)
	if err != nil {
		fmt.Fprintf(os.Stdout, "error %v\n", err)
	} else {
		fmt.Fprintf(os.Stdout, "session %d\n", sid)
	}
	os.Exit(0)
}

func TestDetachStartsOwnSession(t *testing.T) {
	t.Parallel()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(t.TempDir(), "detached.log")
	args := []string{"-test.run=^TestDetachReportSessionHelper$", detachSessionMarker}
	pid, err := Start(exe, t.TempDir(), args, logPath, store.OpOriginAuto)
	if err != nil {
		t.Fatal(err)
	}

	// The child exits on its own; the session is read from its log, since a finished process
	// has no session to query.
	var log string
	testenv.Eventually(t, "the detached command's session in its log", func() bool {
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		log = string(b)
		return strings.HasSuffix(log, "\n")
	})
	var sid int
	if _, err := fmt.Sscanf(log, "session %d", &sid); err != nil {
		t.Fatalf("log = %q, want a session id line: %v", log, err)
	}
	// The child is its own session leader, so its session id is its pid, not the test's.
	if own, _ := getsid(0); sid == own {
		t.Errorf("the detached command runs in the test's session %d, want its own", own)
	}
	if sid != pid {
		t.Errorf("session = %d, want the detached command's own pid %d", sid, pid)
	}
}

func TestDetachAppendsToExistingLog(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), "detached.log")
	if err := os.WriteFile(logPath, []byte("earlier\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Start("/bin/sh", t.TempDir(), []string{"-c", "echo later"}, logPath, store.OpOriginAuto); err != nil {
		t.Fatal(err)
	}
	var log string
	testenv.Eventually(t, "the command's output appended to the log", func() bool {
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		log = string(b)
		return strings.Contains(log, "later\n")
	})
	if !strings.HasPrefix(log, "earlier\n") {
		t.Errorf("log = %q, want the earlier content kept", log)
	}
}

func TestDetachGivesCommandEmptyStdin(t *testing.T) {
	t.Parallel()
	logPath := filepath.Join(t.TempDir(), "detached.log")
	// read fails at once on /dev/null; a terminal or an open pipe would make it wait instead.
	script := "if read -r line; then echo got-input; else echo stdin-empty; fi"
	if _, err := Start("/bin/sh", t.TempDir(), []string{"-c", script}, logPath, store.OpOriginAuto); err != nil {
		t.Fatal(err)
	}
	var log string
	testenv.Eventually(t, "the command's view of stdin in its log", func() bool {
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		log = string(b)
		return strings.Contains(log, "stdin-empty\n") || strings.Contains(log, "got-input\n")
	})
	if !strings.Contains(log, "stdin-empty\n") {
		t.Errorf("log = %q, want the command to read empty stdin", log)
	}
}

func TestDetachMissingExecutableNamesCommand(t *testing.T) {
	t.Parallel()
	exe := filepath.Join(t.TempDir(), "no-such-mill")
	_, err := Start(exe, t.TempDir(), []string{"run", "g1"}, filepath.Join(t.TempDir(), "detached.log"), store.OpOriginAuto)
	if err == nil {
		t.Fatal("Start of a missing executable succeeded")
	}
	if !strings.Contains(err.Error(), exe) || !strings.Contains(err.Error(), "run g1") {
		t.Errorf("error = %q, want it to name %s and the arguments", err, exe)
	}
}

func TestDetachRunLogEnvCarriesLogPath(t *testing.T) {
	t.Setenv("MILL_RUN_LOG", "/inherited/stale.log") // an inherited value is replaced
	logPath := filepath.Join(t.TempDir(), "run.log")
	if _, err := Start("/bin/sh", t.TempDir(), []string{"-c", "echo log=$MILL_RUN_LOG"}, logPath, store.OpOriginAuto); err != nil {
		t.Fatal(err)
	}
	testenv.Eventually(t, "the child's MILL_RUN_LOG in its log", func() bool {
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatalf("Start returned without creating the log: %v", err)
		}
		return strings.Contains(string(b), "log="+logPath+"\n")
	})
}
