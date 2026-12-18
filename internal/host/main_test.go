package host

import (
	"flag"
	"os"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// TestMain hides the operator's herdr and tmux sessions, so no test selects the herdr host
// from the inherited environment and reaches a real herdr, and no tmux host opens windows
// in the operator's tmux session. Tests that need the herdr host set HERDR_ENV themselves
// with a fake herdr first on PATH; tmux tests pass their environment through Tmux.Getenv.
// It also keeps every git the tests start from running background maintenance.
func TestMain(m *testing.M) {
	for _, k := range []string{"HERDR_ENV", "HERDR_PANE_ID", "HERDR_WORKSPACE_ID", "TMUX", "TMUX_PANE"} {
		if err := os.Unsetenv(k); err != nil {
			panic(err)
		}
	}
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	flag.Parse()
	hangGuard = hangGuardFor(flag.Lookup("test.timeout"))
	os.Exit(m.Run())
}

// hangGuard is the limit of test waits on processes, panes, files and Wait in code that has
// no *testing.T to ask testenv.HangLimit, such as a host's StartTimeout. It is the whole
// -timeout of the test binary, so a wait reaching it is cut short by the binary's own
// deadline first, and only a genuinely stuck test ever gets there. Tests with a T wait with
// testenv.Eventually, testenv.Receive or testenv.HangContext instead.
var hangGuard = testenv.HangLimitWithoutDeadline

// hangGuardFor returns hangGuard for the -timeout flag f: its value, or
// testenv.HangLimitWithoutDeadline when there is none (-timeout=0 or no flag).
func hangGuardFor(f *flag.Flag) time.Duration {
	if f == nil {
		return testenv.HangLimitWithoutDeadline
	}
	g, ok := f.Value.(flag.Getter)
	if !ok {
		return testenv.HangLimitWithoutDeadline
	}
	if d, ok := g.Get().(time.Duration); ok && d > 0 {
		return d
	}
	return testenv.HangLimitWithoutDeadline
}

// sleepUntilKilled is the argument of sleep for a process that must stay alive until the
// test stops it: 2^31-1 seconds, the most every sleep accepts and longer than any test runs.
const sleepUntilKilled = "2147483647"
