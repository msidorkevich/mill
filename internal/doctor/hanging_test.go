package doctor

import (
	"errors"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// hangingScript returns a shell script that never ends by itself: it blocks reading a FIFO the
// test holds open for writing, without starting another process. Once it runs, it holds
// another FIFO open for writing; running reports whether a process still does, also when the
// script was killed before it did anything. If nothing kills it, it ends when the test closes
// the FIFOs.
func hangingScript(t *testing.T) (script string, running func() bool) {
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
	running = func() bool {
		// A FIFO without a writer is at its end; one with a silent writer would block.
		n, err := syscall.Read(liveFD, make([]byte, 1))
		if errors.Is(err, syscall.EAGAIN) {
			return true
		}
		if err != nil || n != 0 {
			t.Fatalf("read the hanging script's FIFO = %d, %v; want its end or EAGAIN", n, err)
		}
		return false
	}
	return "exec 3>" + testenv.Quote(live) + "; read x <" + testenv.Quote(block), running
}
