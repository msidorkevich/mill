package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/store"
)

// rfgEnv is a pipeline whose gate counts its runs and records whether it got a changed-files
// list (see gateScopeCmd), with room for tasks implementer and verifier runs.
func rfgEnv(t *testing.T, tasks int) (*env, string) {
	t.Helper()
	return gateReuseSetup(t, gateScopeCmd, tasks, nil)
}

// rfgBlock records a failing gate of phase outside an attempt that blocked task id.
func rfgBlock(t *testing.T, e *env, id, phase string) {
	t.Helper()
	res := gate.Result{Commands: []gate.CmdResult{{Cmd: "make check", Exit: 2, Tail: "--- FAIL: TestSomethingElse"}}}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	d := store.TaskGateData{Attempt: 1, Head: "0123456789abcdef", Result: raw}
	switch phase {
	case "sync":
		d.Sync = true
	case "rebase":
		d.Rebase = true
	case "keeper":
		d.Keeper = true
	case "publish":
		d.Publish = true
	default:
		t.Fatalf("unknown phase %q", phase)
	}
	if _, err := e.p.Store.AppendEvent(context.Background(), "task-gate", "", id, d); err != nil {
		t.Fatal(err)
	}
}

// rfgRunVerified runs task id and fails unless it ends verified.
func rfgRunVerified(t *testing.T, e *env, id string) {
	t.Helper()
	if out := e.run(t, id); out.Status != store.TaskVerified {
		t.Fatalf("%s = %+v\n%s", id, out, e.out)
	}
}

// rfgGateAtHead reports whether task id's branch records its gate at its head.
func rfgGateAtHead(t *testing.T, e *env, id string) bool {
	t.Helper()
	br, err := e.p.Store.GetBranch(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return br.GateSHA != "" && br.GateSHA == br.HeadSHA
}

func TestRetryAfterBlockingGateRunsTheFullGate(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"sync", "rebase", "keeper", "publish"} {
		t.Run(phase, func(t *testing.T) {
			t.Parallel()
			e, _ := rfgEnv(t, 1)
			e.task(t, "a")
			rfgBlock(t, e, "a", phase)
			rfgRunVerified(t, e, "a")

			if got := gateScopeSeen(t, e, "a"); got != "unset\n" {
				t.Fatalf("gate saw changed files %q, want no MILL_GATE_CHANGED_FILES\n%s", got, e.out)
			}
			if !gateScopeFullPass(t, e, "a") {
				t.Fatalf("no pass with the full gate fingerprint was recorded\n%s", e.out)
			}
			if !rfgGateAtHead(t, e, "a") {
				t.Fatal("the branch does not record its gate at its head after the full gate passed")
			}
			want := "a a1 gate      runs the full suite: the task was blocked by the " + phase + " gate"
			if !strings.Contains(e.out.String(), want) {
				t.Errorf("log lacks %q:\n%s", want, e.out)
			}
		})
	}
}

func TestRetryWithoutBlockKeepsTheScopedGateNotTheFullGate(t *testing.T) {
	t.Parallel()
	e, _ := rfgEnv(t, 1)
	e.task(t, "a")
	rfgRunVerified(t, e, "a")

	if got := gateScopeSeen(t, e, "a"); got != "hello.txt\n" {
		t.Fatalf("gate saw changed files %q, want the scoped list\n%s", got, e.out)
	}
	if gateScopeFullPass(t, e, "a") {
		t.Fatal("a scoped gate recorded a pass with the full gate fingerprint")
	}
	if strings.Contains(e.out.String(), "runs the full suite") {
		t.Errorf("log says the full suite ran:\n%s", e.out)
	}
}

func TestRetryAfterBlockDoesNotReuseAScopedPassButReusesAFullGatePass(t *testing.T) {
	t.Parallel()
	e, counter := rfgEnv(t, 3)
	e.task(t, "a")
	e.task(t, "b")
	e.task(t, "c")
	// a passes a scoped gate of the tree b and c will have too.
	rfgRunVerified(t, e, "a")
	if n := gateReuseRuns(t, counter); n != 1 {
		t.Fatalf("gate ran %d times for a, want 1", n)
	}

	// b was blocked by a sync gate: the scoped pass of its tree is not reused.
	rfgBlock(t, e, "b", "sync")
	rfgRunVerified(t, e, "b")
	if n := gateReuseRuns(t, counter); n != 2 {
		t.Fatalf("gate ran %d times, want 2 (b does not reuse a's scoped pass)\n%s", n, e.out)
	}
	if got := gateScopeSeen(t, e, "b"); got != "unset\n" {
		t.Fatalf("b's gate saw changed files %q, want none", got)
	}

	// c was blocked too: b's full pass of the same tree is reused.
	rfgBlock(t, e, "c", "rebase")
	rfgRunVerified(t, e, "c")
	if n := gateReuseRuns(t, counter); n != 2 {
		t.Fatalf("gate ran %d times, want 2 (c reuses b's full pass)\n%s", n, e.out)
	}
	if !strings.Contains(e.out.String(), "c a1 gate reused") {
		t.Errorf("log lacks c's reused gate:\n%s", e.out)
	}
	if !rfgGateAtHead(t, e, "c") {
		t.Fatal("c does not record its gate at its head after reusing the full pass")
	}
}
