package config

import (
	"os"
	"testing"
)

// TestMain clears the operator's gate_max_load override, so tests see the configured value.
func TestMain(m *testing.M) {
	if err := os.Unsetenv(MaxLoadEnv); err != nil {
		panic(err)
	}
	os.Exit(m.Run())
}
