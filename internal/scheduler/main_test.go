package scheduler

import (
	"os"
	"testing"

	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/testenv"
)

// TestMain keeps every git the tests start from running background maintenance.
func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	if err := testenv.DisableLoadWait(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}
