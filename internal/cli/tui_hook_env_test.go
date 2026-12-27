package cli

import (
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
)

// tuiHookEnvRepo writes a config with an on_publish hook and hook_env names into a temporary
// repository and returns its root.
func tuiHookEnvRepo(t *testing.T, hookEnv string) string {
	t.Helper()
	root := t.TempDir()
	cfgPath := project.PathsAt(root).Config
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	cfg := "on_publish = \"true\"\nhook_env = " + hookEnv + "\n"
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestTUIHookEnvMissingAndSet(t *testing.T) {
	t.Parallel()
	root := tuiHookEnvRepo(t, `["MILL_TEST_TOKEN"]`)

	missing := tuiMissingHookEnv(Env{Stderr: io.Discard, Getenv: fakeGetenv(nil)})
	names, err := missing(root)
	if err != nil {
		t.Fatalf("missing: %v", err)
	}
	if !slices.Equal(names, []string{"MILL_TEST_TOKEN"}) {
		t.Fatalf("names with MILL_TEST_TOKEN unset = %v; want [MILL_TEST_TOKEN]", names)
	}

	set := tuiMissingHookEnv(Env{Stderr: io.Discard, Getenv: fakeGetenv(map[string]string{"MILL_TEST_TOKEN": "t"})})
	names, err = set(root)
	if err != nil {
		t.Fatalf("set: %v", err)
	}
	if len(names) != 0 {
		t.Fatalf("names with MILL_TEST_TOKEN set = %v; want none", names)
	}
}

func TestTUIHookEnvUnreadableConfigNamesPath(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	cfgPath := project.PathsAt(root).Config
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(cfgPath, []byte("on_publish = [\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	fn := tuiMissingHookEnv(Env{Stderr: io.Discard, Getenv: fakeGetenv(nil)})
	_, err := fn(root)
	if err == nil || !strings.Contains(err.Error(), cfgPath) {
		t.Fatalf("unreadable config: err = %v; want an error naming %s", err, cfgPath)
	}
}
