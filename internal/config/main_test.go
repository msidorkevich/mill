package config

import (
	"os"
	"testing"
)

// Cacheable: the package's environment reads are MaxLoadEnv and TMPDIR (t.TempDir). The go
// test cache keys them on the go command's own environment, which is the same in every gate.
// Tests read fixtures only from t.TempDir and the built-in profiles from the binary
// (profile.Text), never a repository file by path, the home directory, PATH, the network or
// the real time (internal/repotest/cache_inputs_test.go checks the paths and variables).
//
// TestMain clears the operator's gate_max_load override, so tests see the configured value.
func TestMain(m *testing.M) {
	if err := os.Unsetenv(MaxLoadEnv); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
