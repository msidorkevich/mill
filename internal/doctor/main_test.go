package doctor

import (
	"os"
	"testing"

	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/testenv"
)

// Cacheable: every environment variable the tests read is unset or fixed here (the herdr and
// tmux variables, MILL_DB, git maintenance, the load wait), doctor gets its LookPath, Getenv and
// paths injected, and fixtures live under t.TempDir, so nothing machine- or run-dependent
// reaches the go test cache key.
//
// TestMain hides the operator's herdr and tmux sessions, so no test selects those hosts from
// the inherited environment and reaches a real herdr or tmux. Tests that need one set its
// variables themselves with a fake binary. It also keeps every git the tests start from
// running background maintenance.
func TestMain(m *testing.M) {
	for _, k := range []string{"HERDR_ENV", "HERDR_PANE_ID", "HERDR_WORKSPACE_ID", "TMUX", "TMUX_PANE"} {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
	// Existing tests keep a per-repository store; store_test.go passes Options.StorePath.
	if err := os.Setenv("MILL_DB", ".mill/mill.db"); err != nil {
		panic(err)
	}
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}
