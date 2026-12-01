package testenv

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"testing"
)

func TestWriteExecutableRunsWhileOthersFork(t *testing.T) {
	const goroutines = 32
	rounds := 20
	if runtime.GOOS == "darwin" {
		// macOS scans every new executable on its first exec, which takes up to seconds per
		// file; fewer rounds keep the test short there.
		rounds = 4
	}
	dir := t.TempDir()
	errs := make(chan error, goroutines*rounds)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				if g%2 == 1 {
					if err := exec.Command("true").Run(); err != nil {
						errs <- fmt.Errorf("fork true: %w", err)
					}
					continue
				}
				path := filepath.Join(dir, fmt.Sprintf("script-%d-%d", g, r))
				want := fmt.Sprintf("ran %d %d", g, r)
				WriteExecutable(t, path, []byte("#!/bin/sh\necho '"+want+"'\n"))
				var out strings.Builder
				cmd := exec.Command(path)
				cmd.Stdout = &out
				if err := StartRetry(cmd); err != nil {
					errs <- err
					continue
				}
				if err := cmd.Wait(); err != nil {
					errs <- fmt.Errorf("run %s: %w", path, err)
					continue
				}
				if got := strings.TrimSpace(out.String()); got != want {
					errs <- fmt.Errorf("run %s: output %q, want %q", path, got, want)
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if errors.Is(err, syscall.ETXTBSY) {
			t.Errorf("ETXTBSY: %v", err)
		} else {
			t.Error(err)
		}
	}
}

func TestWriteExecutableLeavesOnlyTheFinalFileWithMode0755(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "tool")
	WriteExecutable(t, path, []byte("#!/bin/sh\nexit 0\n"))
	WriteExecutable(t, path, []byte("#!/bin/sh\nexit 3\n"))
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("mode = %o, want 755", got)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "tool" {
		t.Fatalf("directory holds %v, want only tool", entries)
	}
	err = exec.Command(path).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 3 {
		t.Fatalf("run = %v, want exit status 3 from the rewritten file", err)
	}
}

func TestStartRetryReturnsOtherErrorsAtOnceNamingThePath(t *testing.T) {
	path := filepath.Join(t.TempDir(), "missing")
	err := StartRetry(exec.Command(path))
	if err == nil {
		t.Fatal("StartRetry of a missing file succeeded")
	}
	if !strings.Contains(err.Error(), path) {
		t.Fatalf("error %q does not name %s", err, path)
	}
	if strings.Contains(err.Error(), "busy") {
		t.Fatalf("error %q calls a missing file busy", err)
	}
}

func TestCopyExecutableRunsWhileOthersFork(t *testing.T) {
	const goroutines = 32
	rounds := 20
	if runtime.GOOS == "darwin" {
		// macOS scans every new executable on its first exec; fewer rounds keep the test short.
		rounds = 4
	}
	dir := t.TempDir()
	src := filepath.Join(dir, "source")
	const want = "copied ran"
	if err := os.WriteFile(src, []byte("#!/bin/sh\necho '"+want+"'\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	errs := make(chan error, goroutines*rounds)
	var wg sync.WaitGroup
	for g := 0; g < goroutines; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for r := 0; r < rounds; r++ {
				if g%2 == 1 {
					if err := exec.Command("true").Run(); err != nil {
						errs <- fmt.Errorf("fork true: %w", err)
					}
					continue
				}
				path := filepath.Join(dir, fmt.Sprintf("copy-%d-%d", g, r))
				CopyExecutable(t, path, src)
				var out strings.Builder
				cmd := exec.Command(path)
				cmd.Stdout = &out
				if err := StartRetry(cmd); err != nil {
					errs <- err
					continue
				}
				if err := cmd.Wait(); err != nil {
					errs <- fmt.Errorf("run %s: %w", path, err)
					continue
				}
				if got := strings.TrimSpace(out.String()); got != want {
					errs <- fmt.Errorf("run %s: output %q, want %q", path, got, want)
				}
			}
		}(g)
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if errors.Is(err, syscall.ETXTBSY) {
			t.Errorf("ETXTBSY: %v", err)
		} else {
			t.Error(err)
		}
	}
}

func TestCopyExecutableLeavesOnlyTheFinalFileWithMode0755(t *testing.T) {
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "source")
	body := []byte("#!/bin/sh\nexit 4\n")
	if err := os.WriteFile(src, body, 0o600); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	dst := filepath.Join(dir, "tool")
	CopyExecutable(t, dst, src)
	info, err := os.Stat(dst)
	if err != nil {
		t.Fatal(err)
	}
	if got := info.Mode().Perm(); got != 0o755 {
		t.Fatalf("mode = %o, want 755", got)
	}
	got, err := os.ReadFile(dst)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, body) {
		t.Fatalf("copied bytes %q, want %q", got, body)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != "tool" {
		t.Fatalf("directory holds %v, want only tool", entries)
	}
	err = exec.Command(dst).Run()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 4 {
		t.Fatalf("run = %v, want exit status 4 from the copied file", err)
	}
}

func TestCopyExecutableFailsTheTestWhenTheSourceIsMissing(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "missing")
	dst := filepath.Join(dir, "tool")
	fake := &cpxFakeTB{TB: t}
	cpxRun(func() { CopyExecutable(fake, dst, src) })
	if !fake.fatal {
		t.Fatal("CopyExecutable of a missing source did not fail the test")
	}
	if !strings.Contains(fake.msg, src) {
		t.Fatalf("failure %q does not name the source %s", fake.msg, src)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("directory holds %v after a failed copy, want nothing", entries)
	}
}

// cpxFakeTB records Errorf and Fatalf instead of failing the real test; Fatalf ends the
// calling goroutine like testing.T.Fatalf does.
type cpxFakeTB struct {
	testing.TB
	fatal bool
	msg   string
}

func (f *cpxFakeTB) Helper() {}

func (f *cpxFakeTB) Errorf(format string, args ...any) {
	f.msg += fmt.Sprintf(format, args...) + "\n"
}

func (f *cpxFakeTB) Fatalf(format string, args ...any) {
	f.fatal = true
	f.msg += fmt.Sprintf(format, args...) + "\n"
	runtime.Goexit()
}

// cpxRun runs fn on its own goroutine, so a Goexit from cpxFakeTB.Fatalf ends only fn, and
// waits for it to finish.
func cpxRun(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	<-done
}
