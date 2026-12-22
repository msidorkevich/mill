//go:build unix

package host

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"
)

func TestHostFailureClosedHerdrPane(t *testing.T) {
	t.Parallel()
	hh, _, fake := fakeHerdr(t, "")
	hh.Grace = 100 * time.Millisecond
	dir := t.TempDir()
	h, err := hh.Start(context.Background(), ProcSpec{
		Argv:       []string{"/bin/sh", "-c", "sleep " + sleepUntilKilled},
		Env:        []string{"PATH=/usr/bin:/bin"},
		Dir:        dir,
		StdoutPath: filepath.Join(dir, "out"),
	})
	if err != nil {
		t.Fatal(err)
	}
	// Closing the pane from outside kills the wrapper before it writes its exit file.
	if err := KillGroup(waitForPID(t, filepath.Join(fake, "wrapper.pid"))); err != nil {
		t.Fatal(err)
	}
	_, err, _ = waitHerdrResult(t, h)
	if err == nil || !IsHostFailure(err) || !errors.Is(err, ErrHost) {
		t.Fatalf("Wait err = %v, want a host failure", err)
	}
	// The text alone, as a runner reports it, is a host failure too.
	if !IsHostFailureText(err.Error()) {
		t.Fatalf("text %q is not a host failure", err)
	}
	waitFakeGone(t, fake)
}

func TestHostFailureHerdrTabCreateFails(t *testing.T) {
	t.Parallel()
	for name, create := range map[string]string{
		"tab create fails":   `echo 'tab create: invalid workspace' >&2; exit 1`,
		"server unreachable": `echo 'error: herdr server unreachable: connection refused' >&2; exit 1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			hh, _, _ := fakeHerdr(t, create)
			_, err := hh.Start(context.Background(), ProcSpec{Argv: []string{"/bin/true"}, Dir: t.TempDir(), StdoutPath: filepath.Join(t.TempDir(), "out")})
			if err == nil || !IsHostFailure(err) || !errors.Is(err, ErrHost) {
				t.Fatalf("Start err = %v, want a host failure", err)
			}
			if !IsHostFailureText(err.Error()) {
				t.Fatalf("text %q is not a host failure", err)
			}
			// Wrapped further, as a runner does, it stays one.
			if !IsHostFailure(fmt.Errorf("claude runner: %w", err)) {
				t.Fatalf("wrapped %v is not a host failure", err)
			}
		})
	}
}

func TestHostFailureText(t *testing.T) {
	t.Parallel()
	for _, s := range []string{
		"fatal: No user exists for uid 501",
		"error: commit failed: No user exists for uid 501\n",
		"getpwuid(501) failed: no such user",
		"security: SecKeychainSearchCopyNext: The specified keychain could not be found; keychain lookup failed",
		"failed to get credentials from the credential helper",
		"credential-helper osxkeychain: error: not found",
		"herdr host: /usr/local/bin/herdr tab create --label x --cwd /tmp: exit status 1: boom",
	} {
		if !IsHostFailureText(s) || !IsHostFailure(errors.New(s)) {
			t.Errorf("%q is not classified as a host failure", s)
		}
	}
	for _, s := range []string{
		"",
		"the implementer run failed: tests failed",
		"go test: FAIL TestUserLookup",
		"ECONNREFUSED",
		"exit status 1",
	} {
		if IsHostFailureText(s) || IsHostFailure(errors.New(s)) {
			t.Errorf("%q is classified as a host failure", s)
		}
	}
	if IsHostFailure(nil) {
		t.Error("nil is a host failure")
	}
}
