package gitx

import (
	"context"
	"fmt"
	"strings"
	"time"
)

// FetchAttempts is how many times FetchRetry tries a fetch before giving up.
const FetchAttempts = 3

// fetchBackoff is the wait before attempt 2, 3, ... (one entry per retry).
var fetchBackoff = [...]time.Duration{2 * time.Second, 4 * time.Second}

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
// remote. When every attempt failed it returns an error wrapping the last one.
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
