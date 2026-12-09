package cli

import (
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
)

// removedKeyRun runs `mill needs` in a fresh repo whose config sets watch_interval to value.
func removedKeyRun(t *testing.T, value string) result {
	t.Helper()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	path := project.PathsAt(root).Config
	cfg, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	line := "watch_interval = \"" + value + "\"\n"
	if err := os.WriteFile(path, append([]byte(line), cfg...), 0o644); err != nil {
		t.Fatal(err)
	}
	return run(t, root, nil, "needs")
}

func TestRemovedConfigKeyAtFixedValueWarnsOnce(t *testing.T) {
	t.Parallel()
	r := removedKeyRun(t, "1m")
	if r.code != ExitOK {
		t.Fatalf("exit = %d, want OK: %+v", r.code, r)
	}
	if n := strings.Count(r.stderr, "watch_interval"); n != 1 {
		t.Fatalf("stderr names watch_interval %d times, want 1:\n%s", n, r.stderr)
	}
	if !strings.Contains(r.stderr, "warning: ") {
		t.Fatalf("stderr lacks the warning prefix:\n%s", r.stderr)
	}
}

func TestRemovedConfigKeyAtOtherValueFails(t *testing.T) {
	t.Parallel()
	r := removedKeyRun(t, "5m")
	if r.code != ExitError {
		t.Fatalf("exit = %d, want %d: %+v", r.code, ExitError, r)
	}
	if !strings.Contains(r.stderr, "watch_interval") || !strings.Contains(r.stderr, "delete") {
		t.Fatalf("stderr should name the key and say to delete it:\n%s", r.stderr)
	}
}
