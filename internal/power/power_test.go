package power

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParsePmsetAC(t *testing.T) {
	st, err := ParsePmset("Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t100%; charged; 0:00 remaining present: true\n")
	if err != nil || st.OnBattery || st.Level != 100 {
		t.Fatalf("got %+v %v", st, err)
	}
}

func TestParsePmsetBattery(t *testing.T) {
	st, err := ParsePmset("Now drawing from 'Battery Power'\n -InternalBattery-0 (id=1)\t34%; discharging; 2:10 remaining present: true\n")
	if err != nil || !st.OnBattery || st.Level != 34 {
		t.Fatalf("got %+v %v", st, err)
	}
}

func TestParsePmsetCharging(t *testing.T) {
	st, err := ParsePmset("Now drawing from 'AC Power'\n -InternalBattery-0 (id=1)\t57%; charging; 1:00 remaining present: true\n")
	if err != nil || st.OnBattery || st.Level != 57 {
		t.Fatalf("got %+v %v", st, err)
	}
}

func TestParsePmsetNoBattery(t *testing.T) {
	st, err := ParsePmset("Now drawing from 'AC Power'\n")
	if err != nil || st.OnBattery || st.Level != -1 {
		t.Fatalf("got %+v %v", st, err)
	}
}

func TestParsePmsetUnrecognisedFails(t *testing.T) {
	if _, err := ParsePmset("garbage"); err == nil {
		t.Fatal("want error")
	}
}

func TestParseSuppliesMainsOnline(t *testing.T) {
	st := ParseSupplies([]Supply{{Type: "Mains", Online: "1\n"}, {Type: "Battery", Capacity: "80\n", Status: "Charging\n"}})
	if st.OnBattery || st.Level != 80 {
		t.Fatalf("got %+v", st)
	}
}

func TestParseSuppliesMainsOffline(t *testing.T) {
	st := ParseSupplies([]Supply{{Type: "Mains", Online: "0\n"}, {Type: "Battery", Capacity: "42\n", Status: "Discharging\n"}})
	if !st.OnBattery || st.Level != 42 {
		t.Fatalf("got %+v", st)
	}
}

func TestParseSuppliesBatteryDischarging(t *testing.T) {
	st := ParseSupplies([]Supply{{Type: "Battery", Capacity: "15\n", Status: "Discharging\n"}})
	if !st.OnBattery || st.Level != 15 {
		t.Fatalf("got %+v", st)
	}
}

func TestParseSuppliesNoBattery(t *testing.T) {
	st := ParseSupplies([]Supply{{Type: "Mains", Online: "1\n"}})
	if st.OnBattery || st.Level != -1 {
		t.Fatalf("got %+v", st)
	}
	st = ParseSupplies(nil)
	if st.OnBattery || st.Level != -1 {
		t.Fatalf("got %+v", st)
	}
}

func TestLimitsModeOffNoCap(t *testing.T) {
	d := Limits(false, 20, State{OnBattery: true, Level: 5}, nil)
	if d.Battery || d.MaxAgents != 0 || d.MaxGates != 0 || d.Hold {
		t.Fatalf("got %+v", d)
	}
}

func TestLimitsOnACNoCap(t *testing.T) {
	d := Limits(true, 20, State{Level: 50}, nil)
	if d.Battery || d.MaxAgents != 0 || d.MaxGates != 0 || d.Hold {
		t.Fatalf("got %+v", d)
	}
}

func TestLimitsOnBatteryCapsOne(t *testing.T) {
	d := Limits(true, 20, State{OnBattery: true, Level: 34}, nil)
	if !d.Battery || d.MaxAgents != 1 || d.MaxGates != 1 || d.Hold {
		t.Fatalf("got %+v", d)
	}
	if d.Reason != "on battery at 34%: one agent and one gate at a time" {
		t.Fatalf("reason %q", d.Reason)
	}
}

func TestLimitsHoldBelowMinLevel(t *testing.T) {
	d := Limits(true, 20, State{OnBattery: true, Level: 19}, nil)
	if !d.Hold || d.MaxAgents != 1 || d.MaxGates != 1 {
		t.Fatalf("got %+v", d)
	}
	if d = Limits(true, 20, State{OnBattery: true, Level: 20}, nil); d.Hold {
		t.Fatalf("at minLevel must not hold: %+v", d)
	}
	if d = Limits(true, 0, State{OnBattery: true, Level: 1}, nil); d.Hold {
		t.Fatalf("minLevel 0 must not hold: %+v", d)
	}
	if d = Limits(true, 20, State{OnBattery: true, Level: -1}, nil); d.Hold {
		t.Fatalf("unknown level must not hold: %+v", d)
	}
}

func TestLimitsProbeErrorNoCapNoHold(t *testing.T) {
	d := Limits(true, 20, State{OnBattery: true, Level: 1}, errors.New("pmset exploded"))
	if d.Battery || d.MaxAgents != 0 || d.MaxGates != 0 || d.Hold {
		t.Fatalf("got %+v", d)
	}
	if !strings.Contains(d.Reason, "pmset exploded") {
		t.Fatalf("reason %q", d.Reason)
	}
}

// writeSupply creates one power supply entry under root with the given files.
func writeSupply(t *testing.T, root, name string, files map[string]string) string {
	t.Helper()
	d := filepath.Join(root, name)
	if err := os.MkdirAll(d, 0o755); err != nil {
		t.Fatal(err)
	}
	for f, v := range files {
		if err := os.WriteFile(filepath.Join(d, f), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return d
}

func TestSysfsUnreadableTypeReturnsError(t *testing.T) {
	root := t.TempDir()
	d := writeSupply(t, root, "BAT0", map[string]string{"capacity": "80\n", "status": "Discharging\n"})
	// A directory named "type" cannot be read as a file.
	if err := os.Mkdir(filepath.Join(d, "type"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := sysfsProbe{dir: root}.State()
	if err == nil || !strings.Contains(err.Error(), filepath.Join("BAT0", "type")) {
		t.Fatalf("want error naming BAT0/type, got %v", err)
	}
	if st.OnBattery || st.Level != -1 {
		t.Fatalf("got %+v", st)
	}
}

func TestSysfsUnreadableChmodTypeReturnsError(t *testing.T) {
	root := t.TempDir()
	d := writeSupply(t, root, "BAT0", map[string]string{"type": "Battery\n", "capacity": "80\n"})
	if err := os.Chmod(filepath.Join(d, "type"), 0o000); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(d, "type")); err == nil {
		t.Skipf("file mode 000 is still readable here (%q), e.g. running as root", b)
	}
	st, err := sysfsProbe{dir: root}.State()
	if err == nil || !strings.Contains(err.Error(), filepath.Join("BAT0", "type")) {
		t.Fatalf("want error naming BAT0/type, got %v", err)
	}
	if st.Level != -1 {
		t.Fatalf("got %+v", st)
	}
}

func TestSysfsUnreadableMissingTypeReturnsError(t *testing.T) {
	root := t.TempDir()
	writeSupply(t, root, "BAT0", map[string]string{"capacity": "80\n"})
	_, err := sysfsProbe{dir: root}.State()
	if err == nil || !strings.Contains(err.Error(), filepath.Join("BAT0", "type")) {
		t.Fatalf("want error naming BAT0/type, got %v", err)
	}
}

func TestSysfsUnreadableMissingDirIsNoBattery(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "power_supply")
	st, err := sysfsProbe{dir: missing}.State()
	if err != nil {
		t.Fatalf("missing dir must not be an error: %v", err)
	}
	if st.OnBattery || st.Level != -1 {
		t.Fatalf("got %+v", st)
	}
}

func TestSysfsUnreadableOptionalFileMissingIsFine(t *testing.T) {
	root := t.TempDir()
	// A Mains entry has no capacity or status file.
	writeSupply(t, root, "AC", map[string]string{"type": "Mains\n", "online": "0\n"})
	st, err := sysfsProbe{dir: root}.State()
	if err != nil {
		t.Fatalf("missing optional files must not be an error: %v", err)
	}
	if st.OnBattery || st.Level != -1 {
		t.Fatalf("mains without battery must be on power with unknown level, got %+v", st)
	}
}

func TestSysfsUnreadableLimitsReportUnknownState(t *testing.T) {
	root := t.TempDir()
	d := writeSupply(t, root, "BAT0", map[string]string{"capacity": "10\n", "status": "Discharging\n"})
	if err := os.Mkdir(filepath.Join(d, "type"), 0o755); err != nil {
		t.Fatal(err)
	}
	st, err := sysfsProbe{dir: root}.State()
	if err == nil {
		t.Fatal("want error")
	}
	d2 := Limits(true, 20, st, err)
	if d2.Battery || d2.MaxAgents != 0 || d2.MaxGates != 0 || d2.Hold {
		t.Fatalf("unknown state must give no limits: %+v", d2)
	}
	if !strings.Contains(d2.Reason, "power state unknown") {
		t.Fatalf("reason %q", d2.Reason)
	}
}

func TestLimitsFakeProbe(t *testing.T) {
	var p Probe = Fake{St: State{OnBattery: true, Level: 50}}
	st, err := p.State()
	if err != nil || !st.OnBattery || st.Level != 50 {
		t.Fatalf("got %+v %v", st, err)
	}
	want := errors.New("boom")
	if _, err := (Fake{Err: want}).State(); err != want {
		t.Fatalf("got %v", err)
	}
}
