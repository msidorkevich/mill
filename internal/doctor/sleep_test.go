package doctor

import (
	"context"
	"errors"
	"maps"
	"strings"
	"testing"
)

// pmsetCustom is `pmset -g custom` output with the given AC Power sleep line.
func pmsetCustom(acSleep string) string {
	return "Battery Power:\n Sleep On Power Button 1\n displaysleep         2\n sleep                1\n" +
		"AC Power:\n Sleep On Power Button 1\n displaysleep         10\n " + acSleep + "\n disksleep            10\n"
}

// sleepCheck runs doctor on goos with pmset printing out (absent from PATH when out is nil)
// and returns the sleep check and whether doctor reported one.
func sleepCheck(t *testing.T, goos string, out *string, outErr error) (Check, bool) {
	t.Helper()
	tools := maps.Clone(goodTools)
	delete(tools, "pmset")
	if out != nil {
		tools["pmset"] = *out
	}
	o := fakeEnv{tools: tools}.opts(t.TempDir())
	o.GOOS = goos
	if outErr != nil {
		output := o.Output
		o.Output = func(name string, args ...string) (string, error) {
			if strings.HasSuffix(name, "pmset") {
				return "", outErr
			}
			return output(name, args...)
		}
	}
	c, ok := byName(Run(context.Background(), o))["sleep"]
	return c, ok
}

func ptr(s string) *string { return &s }

func TestDoctorSleepWarnsWhenACPowerSleeps(t *testing.T) {
	t.Parallel()
	c, ok := sleepCheck(t, "darwin", ptr(pmsetCustom("sleep                1 (sleep prevented by powerd)")), nil)
	if !ok || c.Status != Warn || c.Detail != sleepWarning {
		t.Fatalf("sleep = %+v (reported %v), want warn %q", c, ok, sleepWarning)
	}
	if !strings.Contains(c.Detail, "sudo pmset -c sleep 0") {
		t.Errorf("sleep detail %q does not name the fix", c.Detail)
	}
}

func TestDoctorSleepOKWhenACPowerSleepIsZero(t *testing.T) {
	t.Parallel()
	c, ok := sleepCheck(t, "darwin", ptr(pmsetCustom("sleep                0")), nil)
	if !ok || c.Status != OK {
		t.Fatalf("sleep = %+v (reported %v), want ok", c, ok)
	}
}

func TestDoctorSleepUnreadableOutputCannotDecide(t *testing.T) {
	t.Parallel()
	for name, out := range map[string]string{
		"garbage":       "pmset: unknown option\n",
		"no AC profile": "Battery Power:\n sleep                0\n",
		"no sleep line": "AC Power:\n displaysleep         10\n",
		"not a number":  pmsetCustom("sleep                never"),
		"empty":         "",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			c, ok := sleepCheck(t, "darwin", ptr(out), nil)
			if !ok || c.Status == OK || !strings.Contains(c.Detail, "could not decide") {
				t.Fatalf("sleep = %+v (reported %v), want a could-not-decide warning, never ok", c, ok)
			}
		})
	}
	c, ok := sleepCheck(t, "darwin", ptr(""), errors.New("exit status 1"))
	if !ok || c.Status == OK || !strings.Contains(c.Detail, "could not decide") {
		t.Fatalf("sleep with failing pmset = %+v (reported %v), want a could-not-decide warning", c, ok)
	}
}

func TestDoctorSleepMissingPmsetCannotDecide(t *testing.T) {
	t.Parallel()
	c, ok := sleepCheck(t, "darwin", nil, nil)
	if !ok || c.Status == OK || !strings.Contains(c.Detail, "could not decide") || !strings.Contains(c.Detail, "pmset is not on PATH") {
		t.Fatalf("sleep without pmset = %+v (reported %v), want a could-not-decide warning naming pmset", c, ok)
	}
}

func TestDoctorSleepSkippedOffMacOS(t *testing.T) {
	t.Parallel()
	if c, ok := sleepCheck(t, "linux", ptr(pmsetCustom("sleep                1")), nil); ok {
		t.Fatalf("sleep = %+v on linux, want no sleep check", c)
	}
}
