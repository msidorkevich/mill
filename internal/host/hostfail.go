package host

import (
	"errors"
	"regexp"
)

// ErrHost marks a failure of the machine or the host that runs workers, not of the agent: the
// herdr server is unreachable, `herdr tab create` fails, a worker's pane is closed from
// outside. Test for it with IsHostFailure, which also recognises such failures from their
// text once they went through a runner or git.
var ErrHost = errors.New("host failure")

// hostError is err marked as a host failure. Its message is err's.
type hostError struct{ err error }

func (e *hostError) Error() string        { return e.err.Error() }
func (e *hostError) Unwrap() error        { return e.err }
func (e *hostError) Is(target error) bool { return target == ErrHost }

// hostFailure marks err as a host failure; nil stays nil.
func hostFailure(err error) error {
	if err == nil || errors.Is(err, ErrHost) {
		return err
	}
	return &hostError{err}
}

// hostFailureText matches the text of host failures: the herdr backend's own failures, and
// user or credential lookups that fail on the machine (the agent cannot fix any of them).
var hostFailureText = regexp.MustCompile(`(?i)` +
	`herdr host: .*(?:pane running the worker .* was closed or killed|tab create|server unreachable|connection refused|not running)` +
	`|no user exists for uid` +
	`|getpwuid` +
	`|unknown userid` +
	`|cannot determine (?:the )?(?:current )?user` +
	`|user: (?:unknown|lookup) user` +
	`|keychain.*(?:fail|error|not found|could not|cannot|unable|denied|locked)` +
	`|(?:fail|error|could not|cannot|unable)\w*.*keychain` +
	`|credential[- ]helper.*(?:fail|error|could not|cannot|unable|not found)` +
	`|(?:fail|error|could not|cannot|unable)\w*.*credential[- ]helper`)

// IsHostFailure reports whether err is a failure of the host or the machine rather than of
// the agent: an error marked with ErrHost, or one whose text names a host failure (see
// IsHostFailureText).
func IsHostFailure(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, ErrHost) || IsHostFailureText(err.Error())
}

// IsHostFailureText reports whether s, such as a runner's error or git's output, names a host
// failure: a herdr pane closed from outside, a failing `herdr tab create`, an unreachable herdr
// server, or a failed user or credential lookup such as `No user exists for uid 501`.
func IsHostFailureText(s string) bool { return hostFailureText.MatchString(s) }
