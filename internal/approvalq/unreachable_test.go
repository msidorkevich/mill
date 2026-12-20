package approvalq

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

const closedByRemote = "Connection closed by 140.82.121.3 port 22"

// failRemote makes every push to the test remote fail with msg.
func failRemote(t *testing.T, e *env, msg string) {
	t.Helper()
	hook := filepath.Join(e.bare, "hooks", "pre-receive")
	testenv.WriteExecutable(t, hook, []byte("#!/bin/sh\necho '"+msg+"' >&2\nexit 1\n"))
}

func TestDrainUnreachableRemoteKeepsTaskQueued(t *testing.T) {
	t.Parallel()
	e := setup(t, "manual")
	ctx := context.Background()
	a, b := e.id("a"), e.id("b")
	for _, id := range []string{a, b} {
		if err := e.s.ApproveTask(ctx, id, 1); err != nil {
			t.Fatal(err)
		}
	}
	failRemote(t, e, closedByRemote)
	res := e.drain(t)
	if len(res.Unreachable) != 1 || res.Unreachable[0].TaskID != a || !strings.Contains(res.Unreachable[0].Err, closedByRemote) {
		t.Fatalf("Unreachable = %+v, want %s with %q", res.Unreachable, a, closedByRemote)
	}
	if len(res.Published) != 0 || len(res.Waiting) != 0 {
		t.Errorf("result = %+v, want nothing published, and b not attempted (not waiting)", res)
	}
	if !strings.Contains(e.out.String(), a+": origin cannot be reached; publishing waits until it can: ") {
		t.Errorf("log lacks the unreachable line:\n%s", e.out)
	}
	for _, id := range []string{a, b} {
		tk, err := e.s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if tk.Status != store.TaskVerified || !tk.Approved || strings.Contains(tk.Reason, "publishing the approved task failed") {
			t.Errorf("%s = status %s approved %v reason %q, want verified, approved, not blocked", id, tk.Status, tk.Approved, tk.Reason)
		}
	}

	// The remote is back: the next drain publishes both.
	if err := os.Remove(filepath.Join(e.bare, "hooks", "pre-receive")); err != nil {
		t.Fatal(err)
	}
	res = e.drain(t)
	if len(res.Unreachable) != 0 || len(res.Published) != 2 {
		t.Fatalf("second drain = %+v\nlog:\n%s", res, e.out)
	}
}

func TestDrainUnreachableIgnoresOtherPublishFailures(t *testing.T) {
	t.Parallel()
	e := setup(t, "manual")
	a := e.id("a")
	if err := e.s.ApproveTask(context.Background(), a, 1); err != nil {
		t.Fatal(err)
	}
	failRemote(t, e, "remote: policy refused the push")
	res := e.drain(t, a)
	if len(res.Unreachable) != 0 {
		t.Fatalf("Unreachable = %+v, want none", res.Unreachable)
	}
	if tk := e.task(t, "a"); tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "publishing the approved task failed") {
		t.Errorf("a = status %s reason %q, want blocked by the publish failure", tk.Status, tk.Reason)
	}
}
