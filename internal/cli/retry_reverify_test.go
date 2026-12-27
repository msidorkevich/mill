package cli

import (
	"context"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// retryReverifyIssue is the finding the verifier gave g1/a's restacked head.
const retryReverifyIssue = "a stray comment in unowned.go stayed in the diff"

// rejectRestackedHead records that the verifier rejected g1/a's current (restacked) head, with
// retryReverifyIssue as the attempt's finding, as a restack's verify does before blocking it.
func rejectRestackedHead(t *testing.T, h retryHeldRepo) {
	t.Helper()
	ctx := context.Background()
	br, err := h.s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	findings := []map[string]any{{"source": "verifier", "file": "unowned.go", "issue": retryReverifyIssue}}
	if _, err := h.s.AppendEvent(ctx, "attempt-findings", "", "g1/a", map[string]any{"attempt": 1, "findings": findings}); err != nil {
		t.Fatal(err)
	}
	verdict := map[string]any{"verdict": "fail", "summary": "rejected", "findings": findings}
	if _, err := h.s.AppendEvent(ctx, "task-verdict", "", "g1/a", map[string]any{"attempt": 1, "head": br.HeadSHA, "verdict": verdict}); err != nil {
		t.Fatal(err)
	}
}

// retryReverifyEach runs test for a task the verifier rejected after a restack, held for a
// flaky gate or blocked by the restack only, retried each way.
func retryReverifyEach(t *testing.T, test func(t *testing.T, h retryHeldRepo, args []string)) {
	for _, held := range []bool{true, false} {
		for _, args := range [][]string{{"task", "retry", "g1/a"}, {"run", "g1", "--retry-blocked"}} {
			name := "restack-blocked "
			if held {
				name = "flaky-held "
			}
			t.Run(name+strings.Join(args, " "), func(t *testing.T) {
				t.Parallel()
				h := newRetryHeldRepo(t, store.TaskVerified)
				if !held {
					br, err := h.s.GetBranch(context.Background(), "g1/a")
					if err != nil {
						t.Fatal(err)
					}
					if err := h.s.SetBranchGate(context.Background(), "g1/a", br.HeadSHA); err != nil {
						t.Fatal(err)
					}
				}
				rejectRestackedHead(t, h)
				test(t, h, args)
			})
		}
	}
}

func TestRetryAfterFailedVerifierVerdictImplementsAndVerifiesAgain(t *testing.T) {
	t.Parallel()
	retryReverifyEach(t, func(t *testing.T, h retryHeldRepo, args []string) {
		saved := filepath.Join(t.TempDir(), "prompt")
		impl := `{"save_prompt": ` + strconv.Quote(saved) + `, "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "two\n"}}`
		h.script(t, impl, flakyRetryPass, "")
		r := groupBRun(t, h.root, args...)
		if r.code != ExitOK || !strings.Contains(r.stdout, "verified again") || !strings.Contains(r.stdout, "Next: mill run g1") {
			t.Fatalf("%s: %+v; want it to say g1/a is verified again and name `mill run g1`", strings.Join(args, " "), r)
		}
		if args[0] == "task" {
			tk := h.task(t, "g1/a")
			if tk.Status != store.TaskPending || tk.Approved {
				t.Fatalf("g1/a = %s (%s), approved %v; want it pending and not approved", tk.Status, tk.Reason, tk.Approved)
			}
			if n := h.countAttempts(t); n != h.attempts {
				t.Fatalf("g1/a has %d attempts after task retry, want %d", n, h.attempts)
			}
			if r = groupBRun(t, h.root, "run", "g1"); r.code != ExitOK {
				t.Fatalf("run: %+v", r)
			}
		}
		if n := h.countAttempts(t); n <= h.attempts {
			t.Errorf("g1/a has %d attempts, want more than %d: it was not implemented again", n, h.attempts)
		}
		prompt, err := os.ReadFile(saved)
		if err != nil {
			t.Fatalf("the implementer did not run again: %v\n%s", err, r.stdout)
		}
		if !strings.Contains(string(prompt), retryReverifyIssue) {
			t.Errorf("the next attempt's prompt lacks the verifier's finding %q:\n%s", retryReverifyIssue, prompt)
		}
		if tk := h.task(t, "g1/a"); tk.Status != store.TaskVerified {
			t.Errorf("g1/a = %s (%s) after its new attempt, want verified", tk.Status, tk.Reason)
		}
	})
}

func TestRetryWithAPassingVerdictAfterTheFailureRestoresVerified(t *testing.T) {
	t.Parallel()
	h := newRetryHeldRepo(t, store.TaskVerified)
	rejectRestackedHead(t, h)
	br, err := h.s.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	verdict := map[string]any{"verdict": "pass", "summary": "ok", "findings": []any{}}
	if _, err := h.s.AppendEvent(context.Background(), "task-verdict", "", "g1/a", map[string]any{"attempt": 1, "head": br.HeadSHA, "verdict": verdict}); err != nil {
		t.Fatal(err)
	}
	for _, e := range h.events(t) {
		h.seq = e.Seq
	}
	r := run(t, h.root, nil, "task", "retry", "g1/a")
	h.want(t, store.TaskVerified, r)
}
