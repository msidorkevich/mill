package gitx

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"time"
)

// flockMessages are the error formats of flockExclusive. Each is called with the lock path as
// its first argument and, as the second, the error (open, flock, canceled) or the timeout
// (timeout).
type flockMessages struct {
	open, flock, timeout, canceled string
}

// lockWaitKey is the context key of a func(path string) that is called when a caller finds the
// lock with lock file path held and is about to wait for it. Only tests set it, to know that a
// caller has reached the wait.
type lockWaitKey struct{}

// lockWaiting calls the lockWaitKey function of ctx, if there is one, with path.
func lockWaiting(ctx context.Context, path string) {
	if f, ok := ctx.Value(lockWaitKey{}).(func(string)); ok {
		f(path)
	}
}

// flockExclusive opens path (creating it with mode 0644 if missing) and takes an exclusive
// flock on it, retrying every poll until it succeeds, timeout passes (never when timeout is
// zero) or ctx is done. The returned file holds the lock; closing it releases the lock. The
// file is never deleted.
func flockExclusive(ctx context.Context, path string, poll, timeout time.Duration, msg flockMessages) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o644)
	if err != nil {
		return nil, fmt.Errorf(msg.open, path, err)
	}
	var deadline <-chan time.Time
	if timeout > 0 {
		t := time.NewTimer(timeout)
		defer t.Stop()
		deadline = t.C
	}
	var tick *time.Ticker
	defer func() {
		if tick != nil {
			tick.Stop()
		}
	}()
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			f.Close()
			return nil, fmt.Errorf(msg.flock, path, err)
		}
		if errors.Is(err, syscall.EWOULDBLOCK) {
			lockWaiting(ctx, path)
		}
		if tick == nil {
			tick = time.NewTicker(poll)
		}
		select {
		case <-tick.C:
		case <-deadline:
			f.Close()
			return nil, fmt.Errorf(msg.timeout, path, timeout)
		case <-ctx.Done():
			f.Close()
			return nil, fmt.Errorf(msg.canceled, path, ctx.Err())
		}
	}
}
