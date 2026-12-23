package doctor

import (
	"bufio"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// sleepWarning is the detail of the sleep check when the Mac sleeps on AC power.
const sleepWarning = "sleep on power is enabled: an idle Mac sleeps during a run; mill run holds a sleep assertion while work is in flight, or run sudo pmset -c sleep 0"

// checkSleep reads the power settings with `pmset -g custom` and warns when the AC power
// profile lets the Mac sleep (a non-zero sleep). ok is false off macOS: then there is nothing
// to check. A pmset missing from PATH or output it cannot read warns: the check never passes
// undecided.
func checkSleep(opts Options) (c Check, ok bool) {
	if opts.GOOS != "darwin" {
		return Check{}, false
	}
	c = Check{Name: "sleep", Status: Warn}
	bin, err := opts.LookPath("pmset")
	if err != nil {
		c.Detail = fmt.Sprintf("could not decide whether the Mac sleeps on power: pmset is not on PATH: %v; add /usr/bin to PATH, or check System Settings > Energy", err)
		return c, true
	}
	out, err := opts.Output(bin, "-g", "custom")
	if err != nil {
		c.Detail = fmt.Sprintf("could not decide whether the Mac sleeps on power: pmset -g custom failed: %v; check System Settings > Energy, or run sudo pmset -c sleep 0", err)
		return c, true
	}
	minutes, err := acSleep(out)
	if err != nil {
		c.Detail = fmt.Sprintf("could not decide whether the Mac sleeps on power: %v; check System Settings > Energy, or run sudo pmset -c sleep 0", err)
		return c, true
	}
	if minutes != 0 {
		c.Detail = sleepWarning
		return c, true
	}
	c.Status, c.Detail = OK, "sleep on power is disabled (pmset AC Power sleep 0)"
	return c, true
}

// acSleep returns the sleep setting, in minutes, of the AC Power profile in the output of
// `pmset -g custom`. It fails when the output has no AC Power profile or no readable sleep
// setting in it.
func acSleep(out string) (int, error) {
	inAC, sawAC := false, false
	sc := bufio.NewScanner(strings.NewReader(out))
	for sc.Scan() {
		line := sc.Text()
		if !strings.HasPrefix(line, " ") && !strings.HasPrefix(line, "\t") {
			inAC = strings.TrimSpace(line) == "AC Power:"
			sawAC = sawAC || inAC
			continue
		}
		f := strings.Fields(line)
		if !inAC || len(f) < 2 || f[0] != "sleep" {
			continue
		}
		n, err := strconv.Atoi(f[1])
		if err != nil || n < 0 {
			return 0, fmt.Errorf("pmset AC Power sleep is %q, not a number of minutes", f[1])
		}
		return n, nil
	}
	if err := sc.Err(); err != nil {
		return 0, fmt.Errorf("read pmset output: %w", err)
	}
	if !sawAC {
		return 0, errors.New("pmset output has no AC Power profile")
	}
	return 0, errors.New("pmset AC Power profile has no sleep setting")
}
