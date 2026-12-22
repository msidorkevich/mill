//go:build unix

package pipeline

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// herdrRunner is a runner that starts its agent in a herdr tab through a fake herdr binary,
// and fails the way a real runner does when the host fails to start it.
type herdrRunner struct{ h *host.Herdr }

func (herdrRunner) Name() string { return "herdr-fake" }

func (r herdrRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	hd, err := r.h.Start(ctx, host.ProcSpec{Name: req.Name, Argv: []string{"/bin/true"}, Dir: req.Dir,
		StdoutPath: filepath.Join(req.LogDir, "out")})
	if err != nil {
		return runner.Result{}, fmt.Errorf("fake runner: %w", err)
	}
	if _, err := hd.Wait(); err != nil {
		return runner.Result{Status: runner.StatusError, Error: err.Error()}, nil
	}
	return runner.Result{Status: runner.StatusError, Error: "the fake herdr runner never succeeds"}, nil
}

// fakeHerdrBin writes a herdr whose `tab create` runs create.
func fakeHerdrBin(t *testing.T, create string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "herdr")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\ncase \"$1 $2\" in\n'tab create') "+create+" ;;\n*) echo \"unexpected herdr call: $*\" >&2; exit 2 ;;\nesac\n"))
	return bin
}

// wantHostBlock checks that task id is blocked on a host failure whose reason contains what,
// with no attempt counted and a free host-works clear recorded.
func wantHostBlock(t *testing.T, e *env, id string, out Outcome, what string) {
	t.Helper()
	if out.Status != store.TaskBlocked || !out.HostFailed || out.Unreachable || !strings.HasPrefix(out.Reason, "host: ") || !strings.Contains(out.Reason, what) {
		t.Fatalf("outcome = %+v, want blocked with host_failed and reason host: ...%s...\n%s", out, what, e.out)
	}
	if out.Attempts != 0 {
		t.Fatalf("attempts = %d, want 0: a host failure is no attempt", out.Attempts)
	}
	tk, err := e.p.Store.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskBlocked || !strings.HasPrefix(tk.Reason, "host: ") {
		t.Fatalf("task = %s %q, want blocked with reason host: ...", tk.Status, tk.Reason)
	}
	c := blockedClear(t, e, id)
	if c.Kind != store.ClearHostWorks || !c.Free {
		t.Fatalf("block clear = %+v, want host-works with Free set", *c)
	}
}

func TestHostFailureHerdrTabCreateBlocksWithoutAttempt(t *testing.T) {
	t.Parallel()
	for name, create := range map[string]string{
		"tab create fails":   `echo 'tab create: no such workspace' >&2; exit 1`,
		"server unreachable": `echo 'error: herdr server unreachable: connection refused' >&2; exit 1`,
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := setup(t, "grep -q hello hello.txt", runner.Script{}, nil)
			e.p.Runner = herdrRunner{&host.Herdr{Bin: fakeHerdrBin(t, create), Workspace: "w8"}}
			e.task(t, "t1")
			out := e.run(t, "t1")
			wantHostBlock(t, e, "t1", out, "herdr host: ")
		})
	}
}

func TestHostFailureClosedPaneBlocksWithoutAttempt(t *testing.T) {
	t.Parallel()
	closed := "herdr host: the herdr pane running the worker (herdr tab w8:t2) was closed or killed before /tmp/x.exit was written: the attempt is lost"
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {{Error: closed}},
	}, nil)
	e.task(t, "t1")
	out := e.run(t, "t1")
	wantHostBlock(t, e, "t1", out, "was closed or killed")
	wantList(t, "attempts", e.attemptStatuses(t, "t1"), "implementer:error")
}

func TestHostFailureUserLookupInGitBlocksWithoutAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{".gitattributes": "*.txt filter=nouser\n", "hello.txt": "hello\n"})},
	}, nil)
	// git add runs the filter on hello.txt, which fails the way git does when the machine
	// cannot look up the user.
	ctx := context.Background()
	for _, kv := range [][2]string{
		{"filter.nouser.clean", "echo 'fatal: No user exists for uid 501' >&2; exit 128"},
		{"filter.nouser.required", "true"},
	} {
		if _, err := gitx.Run(ctx, e.root, "config", kv[0], kv[1]); err != nil {
			t.Fatal(err)
		}
	}
	e.task(t, "t1")
	out := e.run(t, "t1")
	wantHostBlock(t, e, "t1", out, "No user exists for uid 501")
}

func TestHostFailureVerifierBlocksAsHostFailure(t *testing.T) {
	t.Parallel()
	e := setup(t, "grep -q hello hello.txt", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		runner.RoleVerifier:    {{Error: "git: fatal: No user exists for uid 501"}},
	}, nil)
	e.task(t, "t1")
	out := e.run(t, "t1")
	if out.Status != store.TaskBlocked || !out.HostFailed || !strings.HasPrefix(out.Reason, "host: ") {
		t.Fatalf("outcome = %+v, want blocked with host_failed\n%s", out, e.out)
	}
	if c := blockedClear(t, e, "t1"); c.Kind != store.ClearHostWorks || !c.Free {
		t.Fatalf("block clear = %+v, want host-works with Free set", *c)
	}
}
