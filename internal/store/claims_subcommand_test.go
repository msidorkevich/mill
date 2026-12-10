package store

import (
	"strings"
	"testing"
)

func TestRunsClaimerComparesFirstNonFlagArgument(t *testing.T) {
	const exe = "/usr/local/bin/mill"
	cases := []struct {
		name, cmdline, command string
		want                   bool
	}{
		{"subcommand word later in line", exe + " task show run", "run", false},
		{"run with flags after", exe + " run --watch g1", "run", true},
		{"keep with flag after", exe + " keep --watch", "keep", true},
		{"leading flag skipped", exe + " --verbose run g1", "run", true},
		{"leading flag does not match flag", exe + " --verbose run g1", "--verbose", false},
		{"empty command matches any", exe + " task show run", "", true},
		{"other executable", "/bin/other run", "run", false},
	}
	for _, tc := range cases {
		if got := runsClaimer(tc.cmdline, exe, tc.command); got != tc.want {
			t.Errorf("%s: runsClaimer(%q, %q, %q) = %v, want %v", tc.name, tc.cmdline, exe, tc.command, got, tc.want)
		}
	}
}

// csmGateSlotCommand is the subcommand a gate slot records for the argv of cmdline.
func csmGateSlotCommand(cmdline string) string {
	return millSubcommand(strings.Fields(cmdline))
}

func TestRunsClaimerReadsLeadingFlagsAsGateSlotsDo(t *testing.T) {
	const exe = "/usr/local/bin/mill"
	for _, cmdline := range []string{exe + " --verbose run g1", exe + " -q keep --watch", exe + " --x=1 task show run"} {
		sub := csmGateSlotCommand(cmdline)
		if sub == "" || !runsClaimer(cmdline, exe, sub) {
			t.Errorf("runsClaimer(%q, %q, %q) = false, want true for the gate-slot subcommand", cmdline, exe, sub)
		}
		if sub != "run" && runsClaimer(cmdline, exe, "run") {
			t.Errorf("runsClaimer(%q, %q, \"run\") = true, but the gate-slot subcommand is %q", cmdline, exe, sub)
		}
	}
}
