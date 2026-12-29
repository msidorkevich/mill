// Package power reports whether the machine runs on battery and turns that
// into limits for the scheduler.
package power

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
)

// State is the power state of the machine.
type State struct {
	// OnBattery is true when the machine draws from its battery.
	OnBattery bool
	// Level is the battery charge in percent, -1 when unknown.
	Level int
}

// Probe reads the power state.
type Probe interface {
	State() (State, error)
}

// Fake is a Probe with a fixed answer, for tests of other packages.
type Fake struct {
	St  State
	Err error
}

// State returns the configured state and error.
func (f Fake) State() (State, error) { return f.St, f.Err }

// Real returns the probe for the current platform.
func Real() Probe {
	switch runtime.GOOS {
	case "darwin":
		return pmsetProbe{}
	case "linux":
		return sysfsProbe{dir: "/sys/class/power_supply"}
	}
	return Fake{St: State{Level: -1}}
}

type pmsetProbe struct{}

func (pmsetProbe) State() (State, error) {
	out, err := exec.Command("pmset", "-g", "batt").Output()
	if err != nil {
		return State{Level: -1}, fmt.Errorf("pmset -g batt failed: %w; battery limits are off", err)
	}
	return ParsePmset(string(out))
}

var pmsetLevel = regexp.MustCompile(`(\d+)%`)

// ParsePmset parses the output of `pmset -g batt`.
func ParsePmset(out string) (State, error) {
	st := State{Level: -1}
	switch {
	case strings.Contains(out, "'Battery Power'"):
		st.OnBattery = true
	case strings.Contains(out, "'AC Power'"), strings.Contains(out, "'UPS Power'"):
	default:
		return st, fmt.Errorf("unrecognised pmset output %q", strings.TrimSpace(out))
	}
	if m := pmsetLevel.FindStringSubmatch(out); m != nil {
		st.Level, _ = strconv.Atoi(m[1])
	}
	return st, nil
}

// Supply is one entry of /sys/class/power_supply.
type Supply struct {
	Type     string // "Mains", "Battery", ...
	Online   string // contents of "online"
	Capacity string // contents of "capacity"
	Status   string // contents of "status"
}

// ParseSupplies derives the state from power supplies. No battery means on power.
func ParseSupplies(supplies []Supply) State {
	st := State{Level: -1}
	hasBattery, mains, discharging := false, false, false
	sum, n := 0, 0
	for _, s := range supplies {
		switch strings.TrimSpace(s.Type) {
		case "Mains":
			if strings.TrimSpace(s.Online) == "1" {
				mains = true
			}
		case "Battery":
			hasBattery = true
			if strings.EqualFold(strings.TrimSpace(s.Status), "Discharging") {
				discharging = true
			}
			if c, err := strconv.Atoi(strings.TrimSpace(s.Capacity)); err == nil {
				sum += c
				n++
			}
		}
	}
	if hasBattery && n > 0 {
		st.Level = sum / n
	}
	st.OnBattery = hasBattery && discharging && !mains
	return st
}

type sysfsProbe struct{ dir string }

func (p sysfsProbe) State() (State, error) {
	entries, err := os.ReadDir(p.dir)
	if err != nil {
		if os.IsNotExist(err) {
			return State{Level: -1}, nil
		}
		return State{Level: -1}, fmt.Errorf("read %s: %w; battery limits are off", p.dir, err)
	}
	var supplies []Supply
	for _, e := range entries {
		d := filepath.Join(p.dir, e.Name())
		typ, err := readSupplyFile(filepath.Join(d, "type"), true)
		if err != nil {
			return State{Level: -1}, err
		}
		online, err := readSupplyFile(filepath.Join(d, "online"), false)
		if err != nil {
			return State{Level: -1}, err
		}
		capacity, err := readSupplyFile(filepath.Join(d, "capacity"), false)
		if err != nil {
			return State{Level: -1}, err
		}
		status, err := readSupplyFile(filepath.Join(d, "status"), false)
		if err != nil {
			return State{Level: -1}, err
		}
		supplies = append(supplies, Supply{Type: typ, Online: online, Capacity: capacity, Status: status})
	}
	return ParseSupplies(supplies), nil
}

// readSupplyFile reads one sysfs file of a power supply. A missing file is an
// empty value when it is optional; any other read error, and a missing
// required file, is returned.
func readSupplyFile(path string, required bool) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !required {
			return "", nil
		}
		return "", fmt.Errorf("read %s: %w; power state unknown, battery limits are off", path, err)
	}
	return string(b), nil
}

// Decision is the policy outcome for one power state.
type Decision struct {
	Battery   bool
	MaxAgents int // 0 means no cap
	MaxGates  int // 0 means no cap
	Hold      bool
	Reason    string
}

// Limits applies the battery policy. A probe error means the power state is
// unknown: no limits apply, and the reason reports the unknown state with the
// error.
func Limits(mode bool, minLevel int, st State, err error) Decision {
	if !mode {
		return Decision{Reason: "battery limits off"}
	}
	if err != nil {
		return Decision{Reason: fmt.Sprintf("power state unknown (%v): no battery limits", err)}
	}
	if !st.OnBattery {
		return Decision{Reason: "on power: no limits"}
	}
	d := Decision{Battery: true, MaxAgents: 1, MaxGates: 1}
	at := "on battery"
	if st.Level >= 0 {
		at = fmt.Sprintf("on battery at %d%%", st.Level)
	}
	if st.Level >= 0 && minLevel > 0 && st.Level < minLevel {
		d.Hold = true
		d.Reason = fmt.Sprintf("%s, below %d%%: holding new work", at, minLevel)
		return d
	}
	d.Reason = at + ": one agent and one gate at a time"
	return d
}
