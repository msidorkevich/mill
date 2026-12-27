package host

import (
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

func TestMarkedProcessesSkipsZombiesAndExitingProcesses(t *testing.T) {
	t.Parallel()
	ps := filepath.Join(t.TempDir(), "ps")
	testenv.WriteExecutable(t, ps, []byte(`#!/bin/sh
case "$1" in
-E) printf '%s\n' "11 a MILL_ATTEMPT=m" "12 b MILL_ATTEMPT=m" "13 c MILL_ATTEMPT=m" "14 d MILL_ATTEMPT=other" "15 e MILL_ATTEMPT=m";;
*) printf '%s\n' "11 S /usr/bin/live" "12 Z <defunct>" "13 ?E /usr/bin/exiting" "14 S /usr/bin/other" "15 SE+ /usr/bin/exiting";;
esac
`))
	ls, err := markedProcessesFrom(ps, "m")
	if err != nil {
		t.Fatal(err)
	}
	if want := []Leftover{{PID: 11, Command: "live"}}; !slices.Equal(ls, want) {
		t.Fatalf("markedProcessesFrom = %v, want %v", ls, want)
	}
}

// pesPs writes a fake ps that prints out for ps -E and fails otherwise.
func pesPs(t *testing.T, out string) string {
	t.Helper()
	ps := filepath.Join(t.TempDir(), "ps")
	testenv.WriteExecutable(t, ps, []byte("#!/bin/sh\n[ \"$1\" = -E ] || exit 3\ncat <<'END'\n"+out+"END\n"))
	return ps
}

func TestProcessTableReadsParentGroupStartAndEnvironmentState(t *testing.T) {
	t.Parallel()
	ps := pesPs(t, `   21     1    21 Ss   Thu Dec 24 19:26:33 2026     /usr/bin/marked --flag HOME=/h MILL_ATTEMPT=m
   22    21    21 S    Thu Dec 24 19:26:34 2026     /usr/bin/unmarked PATH=/bin MILL_ATTEMPT=other
   23    22    21 SN   Thu Dec 24 19:26:35 2026     sleep 30
   24    21    21 Z    Thu Dec 24 19:26:36 2026     <defunct>
   25    21    21 SE   Thu Dec 24 19:26:37 2026     /usr/bin/exiting MILL_ATTEMPT=m
   26    21    21 S    Thu Dec 24 19:26:38 2026     /bin/sleep 2147483647 PATH=/usr/bin:/bin MILL_ATTEMPT=m
   27    22    21 S    Thu Dec 24 19:26:39 2026     /bin/sleep 2147483647 PATH=/usr/bin:/bin
`)
	all, err := processTableFrom(ps, "m")
	if err != nil {
		t.Fatal(err)
	}
	start := time.Date(2026, 12, 24, 19, 26, 33, 0, time.Local)
	want := map[int]ProcInfo{
		21: {PID: 21, PPID: 1, PGID: 21, Start: start, Command: "marked", Env: EnvMarked},
		22: {PID: 22, PPID: 21, PGID: 21, Start: start.Add(time.Second), Command: "unmarked", Env: EnvUnmarked},
		23: {PID: 23, PPID: 22, PGID: 21, Start: start.Add(2 * time.Second), Command: "sleep", Env: EnvHidden},
		// A /bin/sleep whose environment ps shows is read like any other process.
		26: {PID: 26, PPID: 21, PGID: 21, Start: start.Add(5 * time.Second), Command: "sleep", Env: EnvMarked},
		27: {PID: 27, PPID: 22, PGID: 21, Start: start.Add(6 * time.Second), Command: "sleep", Env: EnvUnmarked},
	}
	if !maps.Equal(all, want) {
		t.Fatalf("processTableFrom = %v, want %v", all, want)
	}
}

func TestProcessTableFailsWhenPsFailsOrPrintsGarbage(t *testing.T) {
	t.Parallel()
	failing := filepath.Join(t.TempDir(), "ps")
	testenv.WriteExecutable(t, failing, []byte("#!/bin/sh\nexit 1\n"))
	for name, ps := range map[string]string{
		"fails":   failing,
		"missing": filepath.Join(t.TempDir(), "absent"),
		"garbage": pesPs(t, "x 1 1 S Thu Dec 24 19:26:33 2026 cmd\n"),
		"short":   pesPs(t, "21 1 21 S\n"),
	} {
		if _, err := processTableFrom(ps, "m"); err == nil || !strings.Contains(err.Error(), "list processes with ps -E -x") {
			t.Errorf("%s: processTableFrom error = %v, want one naming ps -E -x", name, err)
		}
	}
}
