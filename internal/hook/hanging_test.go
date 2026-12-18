package hook

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// hangingCommand is a shell command that never ends by itself: it blocks reading a FIFO the
// test holds open for writing. Once it runs, it holds another FIFO open for writing, so the
// test sees whether any of its processes is left without knowing their pids, also when it was
// killed before it did anything. If nothing kills it, it ends when the test closes the FIFOs.
type hangingCommand struct {
	script string
	live   int // the read end of the FIFO the command holds open
}

func newHangingCommand(t *testing.T) hangingCommand {
	t.Helper()
	dir := t.TempDir()
	open := func(name string, mode int) (string, int) {
		path := filepath.Join(dir, name)
		if err := syscall.Mkfifo(path, 0o600); err != nil {
			t.Fatalf("create FIFO %s: %v", path, err)
		}
		fd, err := syscall.Open(path, mode|syscall.O_NONBLOCK|syscall.O_CLOEXEC, 0)
		if err != nil {
			t.Fatalf("open FIFO %s: %v", path, err)
		}
		t.Cleanup(func() {
			if err := syscall.Close(fd); err != nil {
				t.Errorf("close FIFO %s: %v", path, err)
			}
		})
		return path, fd
	}
	block, _ := open("block", syscall.O_RDWR)
	live, liveFD := open("live", syscall.O_RDONLY)
	return hangingCommand{
		script: "exec 3>" + testenv.Quote(live) + "; read x <" + testenv.Quote(block),
		live:   liveFD,
	}
}

// running reports whether a process of the command holds its FIFO open: reading a FIFO that
// has no writer is at its end, and reading one whose writers are silent would block.
func (h hangingCommand) running(t *testing.T) bool {
	t.Helper()
	n, err := syscall.Read(h.live, make([]byte, 1))
	if errors.Is(err, syscall.EAGAIN) {
		return true
	}
	if err != nil || n != 0 {
		t.Fatalf("read the hanging command's FIFO = %d, %v; want its end or EAGAIN", n, err)
	}
	return false
}

// waitGone waits until no process of the command is left.
func (h hangingCommand) waitGone(t *testing.T) {
	t.Helper()
	testenv.Eventually(t, "every process of the timed-out hook to be gone", func() bool { return !h.running(t) })
}
