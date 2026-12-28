package publish

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

// Defaults of PushRetry.
const (
	DefaultPushTries   = 4
	DefaultPushBackoff = 5 * time.Second
)

// PushRetry sets how a push the forge refuses for a transient reason is tried again. Zero values
// use the defaults.
type PushRetry struct {
	// Tries is the number of pushes in all, the first one included; zero means DefaultPushTries.
	Tries int
	// Backoff is the wait before the second push; it doubles before each later one. Zero means
	// DefaultPushBackoff.
	Backoff time.Duration
	// Sleep waits for d or until ctx ends, in which case it returns the ctx error. Nil waits on
	// a timer.
	Sleep func(ctx context.Context, d time.Duration) error
}

// PushRefusedError is the error of a push the forge refused: Tries pushes were made, and
// Retryable tells whether the last refusal was one a retry could fix.
type PushRefusedError struct {
	Ref, Remote string
	Tries       int
	Retryable   bool
	Err         error
}

func (e *PushRefusedError) Error() string { return e.Err.Error() }

func (e *PushRefusedError) Unwrap() error { return e.Err }

func sleepCtx(ctx context.Context, d time.Duration) error {
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-tm.C:
		return nil
	}
}

// pushRetry runs push, and again after a backoff while it fails with a retryable refusal, up to
// the limit of o.PushRetry. A failure that is not a refusal of the push (the ctx ended) is
// returned as it is; any other is a *PushRefusedError.
func pushRetry(ctx context.Context, o Options, t store.Task, push func() (string, error)) (string, error) {
	tries, backoff, sleep := o.PushRetry.Tries, o.PushRetry.Backoff, o.PushRetry.Sleep
	if tries <= 0 {
		tries = DefaultPushTries
	}
	if backoff <= 0 {
		backoff = DefaultPushBackoff
	}
	if sleep == nil {
		sleep = sleepCtx
	}
	remote, ref := o.Cfg.Remote, ReviewRef(t.ID)
	for n := 1; ; n++ {
		sha, err := push()
		if err == nil {
			return sha, nil
		}
		if ctx.Err() != nil {
			return "", err
		}
		retryable := gitx.PushRetryable(err)
		if !retryable || n >= tries {
			return "", &PushRefusedError{Ref: ref, Remote: remote, Tries: n, Retryable: retryable, Err: err}
		}
		if o.Out != nil {
			fmt.Fprintf(o.Out, "%s: push to %s/%s refused by the forge (%s); retrying in %s (try %d of %d)\n",
				t.ID, remote, ref, pushReason(err), backoff, n+1, tries)
		}
		if err := sleep(ctx, backoff); err != nil {
			return "", err
		}
		backoff *= 2
	}
}

// pushReason is the short reason of a failed push. git ends its text with "error: failed to push
// some refs", so that line says nothing: the reason is the text after "remote:" on the last line that carries one,
// else the text in parentheses of the last "[remote rejected]" line, else the last line that says
// something.
func pushReason(err error) string {
	lines := strings.Split(err.Error(), "\n")
	var rejected, last string
	for i := len(lines) - 1; i >= 0; i-- {
		l := strings.TrimSpace(lines[i])
		if l == "" {
			continue
		}
		if j := strings.Index(l, "remote:"); j >= 0 {
			r := l[j:]
			for strings.HasPrefix(r, "remote:") {
				r = strings.TrimSpace(strings.TrimPrefix(r, "remote:"))
			}
			if r != "" {
				return shortReason(r)
			}
			continue
		}
		if rejected == "" && strings.Contains(l, "[remote rejected]") {
			if a, b := strings.LastIndex(l, "("), strings.LastIndex(l, ")"); a >= 0 && b > a+1 {
				rejected = l[a+1 : b]
			}
		}
		if last == "" && !strings.HasPrefix(l, "error: failed to push some refs") {
			last = l
		}
	}
	switch {
	case rejected != "":
		return shortReason(rejected)
	case last != "":
		return shortReason(last)
	}
	return "unknown reason"
}

func shortReason(l string) string {
	if len(l) > 100 {
		return l[:100] + "..."
	}
	return l
}
