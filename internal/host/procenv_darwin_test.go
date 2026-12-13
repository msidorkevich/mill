package host

import (
	"path/filepath"
	"slices"
	"testing"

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
