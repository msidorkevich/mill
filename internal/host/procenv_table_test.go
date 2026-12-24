//go:build linux

package host

import (
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// pesProc writes a fake proc root with a boot time of btime.
func pesProc(t *testing.T, btime int64) string {
	t.Helper()
	proc := t.TempDir()
	pesWrite(t, filepath.Join(proc, "stat"), "cpu 1 2 3\nbtime "+strconv.FormatInt(btime, 10)+"\n")
	return proc
}

// pesProcess adds process pid to proc with the given state, parent, group, start in clock
// ticks and environment entries. A nil env makes environ unreadable.
func pesProcess(t *testing.T, proc string, pid int, name, state string, ppid, pgid int, ticks uint64, env []string) {
	t.Helper()
	dir := filepath.Join(proc, strconv.Itoa(pid))
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Fields 3 to 22: state ppid pgrp, then 16 fields, then starttime.
	rest := []string{state, strconv.Itoa(ppid), strconv.Itoa(pgid)}
	for range 16 {
		rest = append(rest, "0")
	}
	rest = append(rest, strconv.FormatUint(ticks, 10), "0", "0")
	pesWrite(t, filepath.Join(dir, "stat"), strconv.Itoa(pid)+" ("+name+") "+strings.Join(rest, " ")+"\n")
	if env == nil {
		// Reading a directory fails, as reading another user's environ does.
		if err := os.Mkdir(filepath.Join(dir, "environ"), 0o755); err != nil {
			t.Fatal(err)
		}
		return
	}
	pesWrite(t, filepath.Join(dir, "environ"), strings.Join(env, "\x00")+"\x00")
}

func pesWrite(t *testing.T, path, data string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestProcessTableReadsParentGroupStartAndEnvironmentState(t *testing.T) {
	t.Parallel()
	proc := pesProc(t, 1000)
	hz := procClockTicks(proc) // the fake root has no auxv
	pesProcess(t, proc, 21, "marked", "S", 1, 21, 5*hz, []string{"HOME=/h", AttemptEnv + "=m"})
	pesProcess(t, proc, 22, "un (marked)", "S", 21, 21, 6*hz, []string{"PATH=/bin", AttemptEnv + "=other"})
	pesProcess(t, proc, 23, "hidden", "S", 22, 21, 7*hz, nil)
	pesProcess(t, proc, 24, "zombie", "Z", 21, 21, 8*hz, []string{})
	pesProcess(t, proc, 25, "dead", "X", 21, 21, 9*hz, []string{AttemptEnv + "=m"})
	all, err := processTableFrom(proc, "m")
	if err != nil {
		t.Fatal(err)
	}
	want := map[int]ProcInfo{
		21: {PID: 21, PPID: 1, PGID: 21, Start: time.Unix(1005, 0), Command: "marked", Env: EnvMarked},
		22: {PID: 22, PPID: 21, PGID: 21, Start: time.Unix(1006, 0), Command: "un (marked)", Env: EnvUnmarked},
		23: {PID: 23, PPID: 22, PGID: 21, Start: time.Unix(1007, 0), Command: "hidden", Env: EnvHidden},
	}
	if !maps.Equal(all, want) {
		t.Fatalf("processTableFrom = %v, want %v", all, want)
	}
}

func TestProcessTableFailsWhenProcCannotBeRead(t *testing.T) {
	t.Parallel()
	missing := filepath.Join(t.TempDir(), "absent")
	if _, err := processTableFrom(missing, "m"); err == nil || !strings.Contains(err.Error(), "list processes in "+missing) {
		t.Errorf("missing root: processTableFrom error = %v, want one naming %s", err, missing)
	}
	noBoot := t.TempDir()
	if _, err := processTableFrom(noBoot, "m"); err == nil || !strings.Contains(err.Error(), "read the boot time") {
		t.Errorf("no boot time: processTableFrom error = %v, want one naming the boot time", err)
	}
	garbage := pesProc(t, 1000)
	if err := os.Mkdir(filepath.Join(garbage, "21"), 0o755); err != nil {
		t.Fatal(err)
	}
	pesWrite(t, filepath.Join(garbage, "21", "stat"), "garbage\n")
	if _, err := processTableFrom(garbage, "m"); err == nil || !strings.Contains(err.Error(), "read process 21") {
		t.Errorf("garbage stat: processTableFrom error = %v, want one naming process 21", err)
	}
}
