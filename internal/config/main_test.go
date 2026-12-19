package config

import (
	"os"
	"testing"
)

// Cacheable: the package's only environment read is MaxLoadEnv, which TestMain unsets, so the
// go test cache key is the same on every run. Tests read fixtures only from t.TempDir, never
// the home directory, PATH, the network or the real time.
//
// TestMain clears the operator's gate_max_load override, so tests see the configured value.
func TestMain(m *testing.M) {
	if err := os.Unsetenv(MaxLoadEnv); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
