package gitx

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// FetchAttempts is how many times FetchRetry tries a fetch before giving up.
const FetchAttempts = 3

// fetchBackoff is the wait before attempt 2, 3, ... (one entry per retry).
var fetchBackoff = [...]time.Duration{2 * time.Second, 4 * time.Second}

// Lock waits: a fetch that fails on a git lock file held by another git process in the repository
// is retried for as long as the lock file exists, checking it every lockWait (the injected sleep
// is for network backoff). The wait does not depend on how long the lock is held: it ends when
// the file is removed, when ctx is done, or when the file's mtime is older than staleLockAge by
// lockNow, which tests replace.
const staleLockAge = 10 * time.Minute

var (
	lockWait = 250 * time.Millisecond
	lockNow  = time.Now
)

// lockPath returns the lock file named in git's "Unable to create '<path>': File exists" error,
// resolved against dir when relative, or "" when err names none.
func lockPath(err error, dir string) string {
	m := err.Error()
	const pre = "Unable to create '"
	i := strings.Index(m, pre)
	if i < 0 {
		return ""
	}
	rest := m[i+len(pre):]
	j := strings.Index(rest, "': File exists")
	if j <= 0 {
		return ""
	}
	p := rest[:j]
	if !filepath.IsAbs(p) {
		p = filepath.Join(dir, p)
	}
	return p
}

// IsLockError reports whether err is git failing because another git process holds a lock file.
func IsLockError(err error) bool {
	if err == nil {
		return false
	}
	m := err.Error()
	return strings.Contains(m, "Another git process seems to be running") ||
		(strings.Contains(m, "Unable to create") && strings.Contains(m, ".lock"))
}

// SleepContext waits for d or until ctx is done, and returns ctx's error in the latter case.
func SleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// FetchRetry runs fetch (Fetch when nil) up to FetchAttempts times, calling sleep (SleepContext
// when nil) between attempts. It stops at once when ctx is done and does not retry an invalid
// remote. When every attempt failed it returns an error wrapping the last one. A fetch that fails
// on a git lock is retried while the lock file exists, without using up an attempt (see waitLock).
func FetchRetry(ctx context.Context, fetch func(ctx context.Context, dir, remote string) error, sleep func(ctx context.Context, d time.Duration) error, dir, remote string) error {
	if fetch == nil {
		fetch = Fetch
	}
	if sleep == nil {
		sleep = SleepContext
	}
	if strings.HasPrefix(remote, "-") || remote == "" {
		return fmt.Errorf("fetch: invalid remote %q", remote)
	}
	var last error
	for i := 0; i < FetchAttempts; i++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("fetch %s: stopped before attempt %d: %w", remote, i+1, err)
		}
		last = fetch(ctx, dir, remote)
		if last == nil {
			return nil
		}
		if IsLockError(last) {
			// Not a network failure: wait for the lock to go and retry without using up a network attempt.
			if err := waitLock(ctx, last, dir, remote); err != nil {
				return err
			}
			i--
			continue
		}
		if ctx.Err() != nil {
			return last
		}
		if i == FetchAttempts-1 {
			break
		}
		if err := sleep(ctx, fetchBackoff[i]); err != nil {
			return fmt.Errorf("fetch %s: stopped while waiting to retry: %w", remote, err)
		}
	}
	return fmt.Errorf("fetch %s: could not reach remote %s after %d attempts: %w; the next pass retries", remote, remote, FetchAttempts, last)
}

// waitLock decides what to do about the git lock error lockErr: it returns nil once the fetch
// should be retried (the lock file is gone, or lockWait passed while it is held and not stale),
// and an error when the fetch must end: no lock path in the error, a stale lock, a lock file
// that cannot be read, or ctx done.
func waitLock(ctx context.Context, lockErr error, dir, remote string) error {
	path := lockPath(lockErr, dir)
	if path == "" {
		return fmt.Errorf("fetch %s: a git lock in %s blocked the fetch and its path is not in git's error: %w; the next pass retries", remote, dir, lockErr)
	}
	st, err := os.Stat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("fetch %s: cannot read git lock %s: %v (git: %w); fix its permissions or the next pass retries", remote, path, err, lockErr)
	}
	if age := lockNow().Sub(st.ModTime()); age > staleLockAge {
		return fmt.Errorf("fetch %s: git lock %s is stale (last modified %s ago, more than %s): %w; remove the stale lock file %s", remote, path, age.Round(time.Second), staleLockAge, lockErr, path)
	}
	if err := SleepContext(ctx, lockWait); err != nil {
		return fmt.Errorf("fetch %s: stopped while waiting for git lock %s to be released: %w", remote, path, err)
	}
	return nil
}
