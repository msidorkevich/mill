package doctor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/power"
)

// pwcheckRun runs doctor in a fresh repository with the battery_mode setting in cfgText and
// the power probe p, and returns the power check.
func pwcheckRun(t *testing.T, cfgText string, p power.Probe) Check {
	t.Helper()
	dir := gitRepo(t)
	initRepo(t, dir, cfgText)
	o := fakeEnv{tools: goodTools}.opts(dir)
	o.Power = p
	c, ok := byName(Run(context.Background(), o))["power"]
	if !ok {
		t.Fatal("no power check in the report")
	}
	return c
}

func TestPowerCheckFailsOnProbeErrorWithBatteryModeOn(t *testing.T) {
	t.Parallel()
	probeErr := errors.New("open /sys/class/power_supply: permission denied")
	c := pwcheckRun(t, "check_cmd = \"go test ./...\"\nbattery_mode = true\n", power.Fake{Err: probeErr})
	if c.Status != Fail {
		t.Fatalf("power status = %v, want fail; detail %q", c.Status, c.Detail)
	}
	if !strings.Contains(c.Detail, probeErr.Error()) {
		t.Errorf("power detail %q does not name the error %q", c.Detail, probeErr)
	}
	if !strings.Contains(c.Detail, "battery limits are off until it can be read") {
		t.Errorf("power detail %q does not say what happens next", c.Detail)
	}
}

func TestPowerCheckOKOnProbeErrorWithBatteryModeOff(t *testing.T) {
	t.Parallel()
	c := pwcheckRun(t, "check_cmd = \"go test ./...\"\nbattery_mode = false\n", power.Fake{Err: errors.New("unreadable")})
	if c.Status != OK || c.Detail != "battery limits off" {
		t.Fatalf("power = %+v, want ok %q", c, "battery limits off")
	}
}

func TestPowerCheckReportsBatteryReading(t *testing.T) {
	t.Parallel()
	c := pwcheckRun(t, "check_cmd = \"go test ./...\"\nbattery_mode = true\n",
		power.Fake{St: power.State{OnBattery: true, Level: 37}})
	if c.Status != OK || c.Detail != "on battery at 37%" {
		t.Fatalf("power = %+v, want ok %q", c, "on battery at 37%")
	}
}

func TestPowerCheckReportsPowerReading(t *testing.T) {
	t.Parallel()
	c := pwcheckRun(t, "check_cmd = \"go test ./...\"\nbattery_mode = true\n",
		power.Fake{St: power.State{Level: -1}})
	if c.Status != OK || c.Detail != "on power" {
		t.Fatalf("power = %+v, want ok %q", c, "on power")
	}
}
