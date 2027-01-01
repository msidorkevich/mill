package store

import (
	"os"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// TestMain keeps every git the tests start from running background maintenance, and starts
// fresh databases from a migrated template.
func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	UseTestTemplate()
	os.Exit(m.Run())
}
