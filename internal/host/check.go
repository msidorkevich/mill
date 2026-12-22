package host

import (
	"context"
	"fmt"
	"os"
	"os/user"
	"strconv"
)

// statusChecker is implemented by a host that can tell cheaply whether it answers.
type statusChecker interface {
	checkStatus(ctx context.Context) error
}

// Check reports whether the host backend works: that it answers (for herdr, a cheap call to
// its server) and that the current user can be looked up. It returns nil when both hold and
// otherwise an ErrHost error naming the failure.
func Check(ctx context.Context, backend Host) error {
	return check(ctx, backend, lookupCurrentUser)
}

// lookupCurrentUser looks up the user running mill by uid, uncached, as git and the agents do.
func lookupCurrentUser() error {
	uid := strconv.Itoa(os.Getuid())
	if _, err := user.LookupId(uid); err != nil {
		return fmt.Errorf("look up the current user (uid %s): %w", uid, err)
	}
	return nil
}

func check(ctx context.Context, backend Host, lookupUser func() error) error {
	if sc, ok := backend.(statusChecker); ok {
		if err := sc.checkStatus(ctx); err != nil {
			return hostFailure(fmt.Errorf("host check: the %s host does not answer: %w", backend.Name(), err))
		}
	}
	if err := lookupUser(); err != nil {
		return hostFailure(fmt.Errorf("host check: %w; git and the agents need the user too: check the machine's user directory", err))
	}
	return nil
}
