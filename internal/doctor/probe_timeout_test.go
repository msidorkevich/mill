package doctor

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// ptimePid reads the pid recorded in pidFile; ok is false while the file is missing.
func ptimePid(t *testing.T, pidFile string) (int, bool) {
	t.Helper()
	b, err := os.ReadFile(pidFile)
	if os.IsNotExist(err) {
		return 0, false
	}
	if err != nil {
		t.Fatalf("read %s: %v", pidFile, err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
	if err != nil {
		t.Fatalf("pid in %s: %v", pidFile, err)
	}
	return pid, true
}

// ptimeAlive reports whether pid still exists; a zombie counts as gone.
func ptimeAlive(pid int) bool {
	if syscall.Kill(pid, 0) != nil {
		return false
	}
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return false
	}
	// The state follows the parenthesised command name.
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i < 0 || i+2 >= len(s) || s[i+2] != 'Z'
}

func TestDoctorProbeTimeoutFailsCheck(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "block")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}
	pidFile := filepath.Join(dir, "pid")
	childFile := filepath.Join(dir, "child")
	script := "#!/bin/sh\n" +
		"echo $$ > " + testenv.Quote(pidFile+".tmp") + " && mv " + testenv.Quote(pidFile+".tmp") + " " + testenv.Quote(pidFile) + "\n" +
		"sleep 300 &\n" +
		"echo $! > " + testenv.Quote(childFile+".tmp") + " && mv " + testenv.Quote(childFile+".tmp") + " " + testenv.Quote(childFile) + "\n" +
		"read line < " + testenv.Quote(fifo) + "\n"
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	testenv.WriteExecutable(t, filepath.Join(bin, "codex"), []byte(script))
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	// The timeout fires only when the test closes expire, after both processes recorded
	// themselves, so the check below proves they were killed rather than never started.
	expire := make(chan time.Time)
	opts := Options{ProbeTimeout: time.Millisecond, ProbeAfter: func(time.Duration) <-chan time.Time { return expire }}
	opts.defaults()
	done := make(chan []Check, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		done <- checkCodex(opts, codexCfg("gpt-6", "gpt-6"))
	}()
	end := testenv.End{What: "checkCodex returned", C: ended}

	pids := map[string]int{}
	for _, f := range []string{pidFile, childFile} {
		testenv.EventuallyUntil(t, "probe to record "+filepath.Base(f), func() bool {
			pid, ok := ptimePid(t, f)
			pids[f] = pid
			return ok
		}, end)
	}
	close(expire)
	checks := testenv.Receive(t, "codex checks", done)

	var got *Check
	for i := range checks {
		if checks[i].Name == "codex" {
			got = &checks[i]
		}
	}
	if got == nil || got.Status != Fail {
		t.Fatalf("codex check = %+v, want Fail", got)
	}
	for _, want := range []string{"codex --version", "did not answer within 1ms"} {
		if !strings.Contains(got.Detail, want) {
			t.Errorf("detail %q lacks %q", got.Detail, want)
		}
	}
	for _, f := range []string{pidFile, childFile} {
		pid := pids[f]
		testenv.Eventually(t, "probe process "+filepath.Base(f)+" ("+strconv.Itoa(pid)+") to be gone", func() bool { return !ptimeAlive(pid) })
	}
}
