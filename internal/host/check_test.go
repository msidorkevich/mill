//go:build unix

package host

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// checkHerdr writes a fake herdr whose `workspace list` runs body and returns the host.
func checkHerdr(t *testing.T, body string) *Herdr {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "herdr")
	script := "#!/bin/sh\ncase \"$1 $2\" in\n'workspace list') " + body + " ;;\n*) echo \"unexpected herdr call: $*\" >&2; exit 2 ;;\nesac\n"
	testenv.WriteExecutable(t, bin, []byte(script))
	return &Herdr{Bin: bin}
}

func TestHostCheckWorkingHerdr(t *testing.T) {
	t.Parallel()
	h := checkHerdr(t, `echo '{"result":{"workspaces":[{"workspace_id":"w8","label":"main"}]}}'`)
	if err := check(context.Background(), h, func() error { return nil }); err != nil {
		t.Fatalf("check = %v, want nil", err)
	}
	if err := Check(context.Background(), h); err != nil {
		t.Fatalf("Check = %v, want nil", err)
	}
}

func TestHostCheckHerdrServerDown(t *testing.T) {
	t.Parallel()
	h := checkHerdr(t, `echo 'error: herdr server unreachable: connection refused' >&2; exit 1`)
	err := Check(context.Background(), h)
	if err == nil {
		t.Fatal("Check = nil for a herdr whose server is down")
	}
	if !strings.Contains(err.Error(), "herdr host does not answer") || !strings.Contains(err.Error(), "server unreachable") {
		t.Fatalf("Check = %v, want it to name the herdr server failure", err)
	}
	if !IsHostFailure(err) {
		t.Fatalf("Check = %v, not a host failure", err)
	}
}

func TestHostCheckUserLookupFails(t *testing.T) {
	t.Parallel()
	err := check(context.Background(), NewExec(), func() error { return errors.New("user: unknown userid 501") })
	if err == nil || !strings.Contains(err.Error(), "unknown userid 501") || !IsHostFailure(err) {
		t.Fatalf("check = %v, want the user lookup failure as a host failure", err)
	}
	if err := check(context.Background(), NewExec(), func() error { return nil }); err != nil {
		t.Fatalf("check of the exec host = %v, want nil", err)
	}
}
