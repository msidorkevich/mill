package config

import (
	"strings"
	"testing"
)

func TestMaxLoadEnvOverridesGateMaxLoad(t *testing.T) {
	limit := 3.0
	for _, tc := range []struct {
		env        string
		configured *float64
		want       float64
	}{
		{"0", &limit, 0},
		{"0", nil, 0},
		{"12.5", &limit, 12.5},
		{"", &limit, 3},
		{"", nil, 16},
	} {
		t.Setenv(MaxLoadEnv, tc.env)
		c := Config{GateMaxLoad: tc.configured}
		if got := c.MaxLoad(8); got != tc.want {
			t.Errorf("%s=%q, gate_max_load %v: MaxLoad(8) = %g, want %g", MaxLoadEnv, tc.env, tc.configured, got, tc.want)
		}
	}
}

func TestInvalidMaxLoadEnvIsAConfigError(t *testing.T) {
	for _, v := range []string{"off", "-1", "NaN"} {
		t.Setenv(MaxLoadEnv, v)
		if err := Default().Validate(); err == nil || !strings.Contains(err.Error(), MaxLoadEnv) {
			t.Errorf("%s=%q: Validate() = %v, want an error naming the variable", MaxLoadEnv, v, err)
		}
	}
}
