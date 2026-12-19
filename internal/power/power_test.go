package power

import (
	"errors"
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
