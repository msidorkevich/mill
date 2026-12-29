package cli

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/doctor"
	"github.com/msidorkevich/mill/internal/power"
)

// dpwrCheck runs `doctor --json` in a repo with battery_mode on and the probe p, and
// returns the power check.
func dpwrCheck(t *testing.T, p power.Probe) doctor.Check {
	t.Helper()
	root := nbatRepo(t, true, 20)
	r := runEnv(t, root, Env{Doctor: tools(machine), PowerProbe: p}, "doctor", "--json")
	var doc struct {
		Checks []doctor.Check `json:"checks"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("not one JSON document: %v\n%+v", err, r)
	}
	for _, c := range doc.Checks {
		if c.Name == "power" {
			return c
		}
	}
	t.Fatalf("no power check in %s", r.stdout)
	return doctor.Check{}
}

func TestDoctorPowerCheckUsesEnvProbeError(t *testing.T) {
	t.Parallel()
	c := dpwrCheck(t, power.Fake{Err: errors.New("probe-broke-x")})
	if c.Status != doctor.Fail || !strings.Contains(c.Detail, "probe-broke-x") {
		t.Fatalf("power = %+v, want fail naming the probe error", c)
	}
}

func TestDoctorPowerCheckUsesEnvProbeReading(t *testing.T) {
	t.Parallel()
	c := dpwrCheck(t, power.Fake{St: power.State{OnBattery: true, Level: 42}})
	if c.Status != doctor.OK || c.Detail != "on battery at 42%" {
		t.Fatalf("power = %+v, want ok on battery at 42%%", c)
	}
}
