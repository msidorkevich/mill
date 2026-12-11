package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

const nothingToRunPrefix = "nothing to run:"

func TestRunSaysNothingToRun(t *testing.T) {
	t.Parallel()
	// a writes the wrong file, so it blocks; c waits for it.
	root := goalRepo(t, fanInScript(`{"wrong.txt": "x\n"}`), "")
	first := groupBRun(t, root, "run", "g1")
	if first.code != ExitNotVerified || strings.Contains(first.stdout, nothingToRunPrefix) {
		t.Fatalf("a run that started tasks: %+v", first)
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	storeReason := func() {
		t.Helper()
		if err := s.SetTaskStatus(ctx, "g1/a", store.TaskBlocked, "", "checks failed\nsee the log"); err != nil {
			t.Fatal(err)
		}
	}
	storeReason()
	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitNotVerified {
		t.Errorf("exit code = %d, want %d", r.code, ExitNotVerified)
	}
	for _, want := range []string{"\nnothing to run: g1/a is blocked (checks failed); retry it with `mill task retry g1/a`\n",
		"status    blocked", "\nBlocked: g1/a blocked (checks failed"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, r.stdout)
		}
	}
	if all := groupBRun(t, root, "run"); strings.Contains(all.stdout, nothingToRunPrefix) {
		t.Errorf("a run without a goal prints the line:\n%s", all.stdout)
	}
	if re := groupBRun(t, root, "run", "g1", "--retry-blocked"); strings.Contains(re.stdout, nothingToRunPrefix) {
		t.Errorf("a run with --retry-blocked prints the line:\n%s", re.stdout)
	}
	// A run that takes up a retry request has something to do.
	if _, err := s.RequestRetry(ctx, "g1"); err != nil {
		t.Fatal(err)
	}
	if req := groupBRun(t, root, "run", "g1"); strings.Contains(req.stdout, nothingToRunPrefix) || !strings.Contains(req.stdout, "g1/a: back to pending") {
		t.Errorf("a run with a retry request: %+v", req)
	}
}

func TestRunSaysNothingToRunNamesTheReopenOfARejectedTask(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, fanInScript(`{"a.txt": "a\n"}`), "")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if r := groupBRun(t, root, "review", "reject", "g1/a", "-m", "wrong idea"); r.code != ExitOK {
		t.Fatalf("reject: %+v", r)
	}
	r := groupBRun(t, root, "run", "g1")
	if r.code != ExitNotVerified || !strings.Contains(r.stdout, "\nnothing to run: g1/a is blocked (") ||
		!strings.Contains(r.stdout, "; reopen it with `mill review reopen g1/a`\n") || strings.Contains(r.stdout, "mill task retry") {
		t.Errorf("run: %+v", r)
	}
}
