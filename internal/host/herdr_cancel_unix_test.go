//go:build unix

package host

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/testenv"
)

// hcancelFake is a fake herdr whose call of one subcommand blocks on a FIFO barrier.
type hcancelFake struct {
	h       *Herdr
	log     string // one line per herdr call
	blocked string // "<herdr pid> <child pid>" once the blocking call waits on the barrier
	fifo    string
}

// hcancelHerdr writes a fake herdr that logs its argv and answers workspace list, tab create,
// pane run and tab close at once, except block ("tab create", ...): that call records its own
// pid and the pid of a child it starts, and waits with the child until the FIFO is written.
// Cleanup writes the FIFO, so a call the host failed to kill ends.
func hcancelHerdr(t *testing.T, block string) *hcancelFake {
	t.Helper()
	dir := t.TempDir()
	f := &hcancelFake{log: filepath.Join(dir, "herdr.log"), blocked: filepath.Join(dir, "blocked"), fifo: filepath.Join(dir, "barrier")}
	if err := syscall.Mkfifo(f.fifo, 0o600); err != nil {
		t.Fatalf("make the barrier FIFO: %v", err)
	}
	t.Cleanup(func() { hcancelRelease(t, f.fifo) })
	script := "#!/bin/sh\n" +
		"echo \"$*\" >> " + shQuote(f.log) + "\n" +
		"if [ \"$1 $2\" = " + shQuote(block) + " ]; then\n" +
		"  cat " + shQuote(f.fifo) + " > /dev/null &\n" +
		"  echo \"$$ $!\" > " + shQuote(f.blocked+".tmp") + " && mv " + shQuote(f.blocked+".tmp") + " " + shQuote(f.blocked) + "\n" +
		"  wait\n" +
		"  exit 0\n" +
		"fi\n" +
		"case \"$1 $2\" in\n" +
		"'workspace list') echo '" + wsTestList + "' ;;\n" +
		"'tab create') echo '" + realTabCreate + "' ;;\n" +
		"'pane run') echo '{}' ;;\n" +
		"'tab close') echo '" + realTabClose + "' ;;\n" +
		"*) echo \"unexpected herdr call: $*\" >&2; exit 2 ;;\n" +
		"esac\n"
	bin := filepath.Join(dir, "herdr")
	testenv.WriteExecutable(t, bin, []byte(script))
	f.h = &Herdr{Bin: bin, Workspace: "w8", Out: &wsTestBuffer{}, Poll: 10 * time.Millisecond, StartTimeout: hangGuard,
		Grace: hangGuard, Pgrun: testenv.PgrunArgv(), CallTimeout: hangGuard}
	return f
}

// hcancelRelease writes the barrier FIFO without blocking, ending any call still waiting on it.
func hcancelRelease(t *testing.T, fifo string) {
	t.Helper()
	fd, err := syscall.Open(fifo, syscall.O_RDWR|syscall.O_NONBLOCK, 0)
	if err != nil {
		t.Errorf("open the barrier FIFO to release the fake herdr: %v", err)
		return
	}
	if _, err := syscall.Write(fd, []byte("go\n")); err != nil {
		t.Errorf("write the barrier FIFO: %v", err)
	}
	if err := syscall.Close(fd); err != nil {
		t.Errorf("close the barrier FIFO: %v", err)
	}
}

// hcancelPIDs returns the pids the blocking call recorded, or nil while it has not.
func hcancelPIDs(path string) []int {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		pid, err := strconv.Atoi(f)
		if err != nil {
			return nil
		}
		pids = append(pids, pid)
	}
	return pids
}

// hcancelStart starts a worker on f's herdr host under ctx and returns a channel with Start's
// error and a channel closed once Start returned.
func hcancelStart(t *testing.T, ctx context.Context, f *hcancelFake) (<-chan error, <-chan struct{}) {
	t.Helper()
	tmp := t.TempDir()
	errs := make(chan error, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		hd, err := f.h.Start(ctx, ProcSpec{Name: "w", Argv: []string{"/bin/sleep", sleepUntilKilled}, Env: []string{"PATH=/usr/bin:/bin"},
			Dir: tmp, StdoutPath: filepath.Join(tmp, "out")})
		if err == nil {
			hd.Kill()
			hd.Wait()
		}
		errs <- err
	}()
	return errs, done
}

func hcancelLogHas(t *testing.T, log, prefix string) bool {
	t.Helper()
	b, err := os.ReadFile(log)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, prefix) {
			return true
		}
	}
	return false
}

func TestHerdrCancelStopsBlockedCall(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		block     string
		workspace string // host.workspace; set to make Start list the workspaces
		closed    bool   // a tab was created before the block and must be closed
		never     string // a herdr call that must not happen after the block
	}{
		{name: "workspace lookup", block: "workspace list", workspace: "btop", never: "tab create"},
		{name: "tab create", block: "tab create", never: "pane run"},
		{name: "pane run", block: "pane run", closed: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := hcancelHerdr(t, tc.block)
			f.h.WorkspaceName = tc.workspace
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			errs, done := hcancelStart(t, ctx, f)
			end := testenv.End{What: "Start returned", C: done}
			testenv.EventuallyUntil(t, "herdr "+tc.block+" to block on the barrier", func() bool { return len(hcancelPIDs(f.blocked)) == 2 }, end)

			cancel()
			err := testenv.Receive(t, "the error of the cancelled Start", errs)
			if err == nil {
				t.Fatal("cancelled Start returned a handle, want an error")
			}
			if !errors.Is(err, context.Canceled) {
				t.Errorf("Start error = %v, want it to wrap context.Canceled", err)
			}
			if errors.Is(err, ErrHost) {
				t.Errorf("Start error = %v is a host failure, want a cancellation", err)
			}
			for _, pid := range hcancelPIDs(f.blocked) {
				waitGone(t, pid)
			}
			if tc.never != "" && hcancelLogHas(t, f.log, tc.never) {
				t.Errorf("herdr %s ran after the cancelled %s:\n%s", tc.never, tc.block, read(t, f.log))
			}
			if got := hcancelLogHas(t, f.log, "tab close w8:t2"); got != tc.closed {
				t.Errorf("tab close called = %v, want %v:\n%s", got, tc.closed, read(t, f.log))
			}
		})
	}
}

func TestHerdrCallTimeoutFailsWithHostError(t *testing.T) {
	t.Parallel()
	f := hcancelHerdr(t, "tab create")
	f.h.CallTimeout = time.Millisecond
	errs, _ := hcancelStart(t, context.Background(), f)
	err := testenv.Receive(t, "the error of Start against a herdr that does not answer", errs)
	if err == nil {
		t.Fatal("Start against a blocked herdr returned a handle, want an error")
	}
	if !errors.Is(err, ErrHost) {
		t.Errorf("Start error = %v, want a host failure (ErrHost)", err)
	}
	if want := "herdr tab create did not answer within 1ms"; !strings.Contains(err.Error(), want) {
		t.Errorf("Start error = %q, want it to contain %q", err, want)
	}
	for _, pid := range hcancelPIDs(f.blocked) {
		waitGone(t, pid)
	}
}
