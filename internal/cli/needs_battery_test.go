package cli

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/power"
)

// nbatRepo makes an initialised repo whose config sets battery_mode and battery_min_level.
func nbatRepo(t *testing.T, mode bool, minLevel int) string {
	t.Helper()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	liveConfigWrite(t, root, fmt.Sprintf("battery_mode = %v\nbattery_min_level = %d\n", mode, minLevel))
	return root
}

// nbatNeeds runs mill needs in root with a fake probe answering st.
func nbatNeeds(t *testing.T, root string, st power.State, args ...string) result {
	t.Helper()
	r := runEnv(t, root, Env{PowerProbe: power.Fake{St: st}}, append([]string{"needs"}, args...)...)
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	return r
}

func TestNeedsBatteryOnBatteryShowsLevelAndOneAgentOneGate(t *testing.T) {
	t.Parallel()
	root := nbatRepo(t, true, 20)
	r := nbatNeeds(t, root, power.State{OnBattery: true, Level: 34})
	for _, want := range []string{"on battery at 34%: one agent and one gate at a time", "plug in", "battery_mode = false"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
}

func TestNeedsBatteryBelowMinLevelSaysNothingStartsAndNamesKey(t *testing.T) {
	t.Parallel()
	root := nbatRepo(t, true, 20)
	r := nbatNeeds(t, root, power.State{OnBattery: true, Level: 12})
	for _, want := range []string{"battery at 12% is below battery_min_level 20: no agent or gate starts", "plug in", "lower battery_min_level"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
}

func TestNeedsBatteryAbsentOnPowerOrWithModeOff(t *testing.T) {
	t.Parallel()
	on := nbatRepo(t, true, 20)
	off := nbatRepo(t, false, 20)
	for name, c := range map[string]struct {
		root string
		st   power.State
	}{
		"on AC":          {on, power.State{Level: 100}},
		"mode off":       {off, power.State{OnBattery: true, Level: 12}},
		"mode off, high": {off, power.State{OnBattery: true, Level: 80}},
	} {
		r := nbatNeeds(t, c.root, c.st)
		if strings.Contains(r.stdout, "battery") {
			t.Errorf("%s: battery item shown:\n%s", name, r.stdout)
		}
		var doc needsDocument
		if err := json.Unmarshal([]byte(nbatNeeds(t, c.root, c.st, "--json").stdout), &doc); err != nil {
			t.Fatal(err)
		}
		for _, it := range doc.Items {
			if it.Kind == needs.KindBattery {
				t.Errorf("%s: battery item in JSON: %+v", name, it)
			}
		}
	}
}

func TestNeedsBatteryJSONCarriesKind(t *testing.T) {
	t.Parallel()
	root := nbatRepo(t, true, 20)
	var doc needsDocument
	if err := json.Unmarshal([]byte(nbatNeeds(t, root, power.State{OnBattery: true, Level: 34}, "--json").stdout), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Items) != 1 || doc.Items[0].Kind != "battery" ||
		!strings.Contains(doc.Items[0].What, "on battery at 34%: one agent and one gate at a time") ||
		!strings.Contains(doc.Items[0].Command, "plug in") {
		t.Errorf("items = %+v", doc.Items)
	}
}
