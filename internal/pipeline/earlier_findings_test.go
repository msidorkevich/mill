package pipeline

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// earlierFindingsLines returns the lines of the earlier-findings section of a prompt.
func earlierFindingsLines(p string) []string {
	const header = "## Findings from earlier attempts (do not reintroduce these mistakes)\n"
	i := strings.Index(p, header)
	if i < 0 {
		return nil
	}
	section := p[i+len(header):]
	if j := strings.Index(section, "\n\n"); j >= 0 {
		section = section[:j]
	}
	var out []string
	for _, l := range strings.Split(section, "\n") {
		if strings.HasPrefix(l, "- (attempt ") {
			out = append(out, l)
		}
	}
	return out
}

// TestRetryPromptCarriesEveryEarlierAttemptsFindings: the verifier fails attempts 1, 2 and 3
// with different findings. The findings of the attempt just before a retry are listed as its
// current findings (the prompt does not repeat them); every attempt before that is listed
// under its own label, newest first.
func TestRetryPromptCarriesEveryEarlierAttemptsFindings(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {
			impl(map[string]string{"hello.txt": "one\n"}),
			impl(map[string]string{"hello.txt": "two\n"}),
			impl(map[string]string{"hello.txt": "three\n"}),
			impl(map[string]string{"hello.txt": "four\n"}),
		},
		runner.RoleVerifier: {
			verdict("fail", "first problem alpha"),
			verdict("fail", "second problem beta"),
			verdict("fail", "third problem gamma"),
			verdict("pass"),
		},
	}, func(c *config.Config) { c.MaxAttempts = 6 })
	e.task(t, "t1")
	out, err := e.p.Run(testenv.HangContext(t), "t1")
	if err != nil || out.Status != store.TaskVerified {
		t.Fatalf("run = %+v, %v; want verified\n%s", out, err, e.out)
	}
	prompts := implementerPrompts(e)
	if len(prompts) != 4 {
		t.Fatalf("implementer prompts = %d, want 4\n%s", len(prompts), e.out)
	}
	if got := earlierFindingsLines(prompts[0]); len(got) != 0 || strings.Contains(prompts[0], "earlier attempts") {
		t.Errorf("attempt 1's prompt has earlier findings %q:\n%s", got, prompts[0])
	}

	// Attempt 3: attempt 2's findings are the current ones, attempt 1's are labelled.
	p3 := prompts[2]
	if !strings.Contains(p3, "second problem beta") {
		t.Errorf("attempt 3's prompt lacks attempt 2's findings:\n%s", p3)
	}
	got := earlierFindingsLines(p3)
	if len(got) != 1 || !strings.HasPrefix(got[0], "- (attempt 1) ") || !strings.Contains(got[0], "first problem alpha") {
		t.Errorf("attempt 3's earlier findings = %q, want attempt 1's only\n%s", got, p3)
	}

	// Attempt 4: attempts 2 and 1 are labelled, attempt 2 first.
	p4 := prompts[3]
	if !strings.Contains(p4, "third problem gamma") {
		t.Errorf("attempt 4's prompt lacks attempt 3's findings:\n%s", p4)
	}
	got = earlierFindingsLines(p4)
	if len(got) != 2 ||
		!strings.HasPrefix(got[0], "- (attempt 2) ") || !strings.Contains(got[0], "second problem beta") ||
		!strings.HasPrefix(got[1], "- (attempt 1) ") || !strings.Contains(got[1], "first problem alpha") {
		t.Errorf("attempt 4's earlier findings = %q, want attempt 2's then attempt 1's\n%s", got, p4)
	}
}

// TestEarlierFindingsReturnsEveryRecordedAttempt: each attempt-findings event of the task is
// returned with its attempt number; events of other tasks are not.
func TestEarlierFindingsReturnsEveryRecordedAttempt(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	ctx := context.Background()
	e.task(t, "t1")
	e.task(t, "t2")
	earlierFindingsAppend(t, e, "t1", 1, `[{"source":"gate","issue":"one"}]`)
	earlierFindingsAppend(t, e, "t2", 1, `[{"source":"gate","issue":"other task"}]`)
	earlierFindingsAppend(t, e, "t1", 2, `[{"source":"verifier","issue":"two"}]`)
	got, err := EarlierFindings(ctx, e.p.Store, "t1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[0].Attempt != 1 || got[1].Attempt != 2 ||
		len(got[0].Findings) != 1 || got[0].Findings[0].Issue != "one" ||
		len(got[1].Findings) != 1 || got[1].Findings[0].Issue != "two" {
		t.Fatalf("EarlierFindings = %+v", got)
	}
}

// earlierFindingsAppend records an attempt-findings event for id's attempt n with raw findings.
func earlierFindingsAppend(t *testing.T, e *env, id string, n int, raw string) {
	t.Helper()
	if _, err := e.p.Store.AppendEvent(context.Background(), "attempt-findings", "", id,
		store.AttemptFindingsData{Attempt: n, Findings: json.RawMessage(raw)}); err != nil {
		t.Fatal(err)
	}
}

// TestEarlierFindingsReadFailureNamesTheTask: a store that cannot be read makes
// EarlierFindings fail with an error naming the task, never an empty success.
func TestEarlierFindingsReadFailureNamesTheTask(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", nil, nil)
	e.task(t, "t1")
	if err := e.p.Store.Close(); err != nil {
		t.Fatal(err)
	}
	got, err := EarlierFindings(context.Background(), e.p.Store, "t1")
	if err == nil || !strings.Contains(err.Error(), "t1") {
		t.Fatalf("EarlierFindings on a closed store = %+v, %v; want an error naming t1", got, err)
	}
}

// TestRetryStopsWhenEarlierFindingsCannotBeRead: a damaged attempt-findings event ends the
// retry with an error naming the task, and no implementer prompt is built without them.
func TestRetryStopsWhenEarlierFindingsCannotBeRead(t *testing.T) {
	t.Parallel()
	e := setup(t, "true", runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "one\n"}), impl(map[string]string{"hello.txt": "two\n"})},
		runner.RoleVerifier:    {verdict("pass"), verdict("pass")},
	}, nil)
	e.task(t, "broken")
	requestsVerified(t, e, "broken")
	// The damaged event is neither the newest nor after the landing, so only reading every
	// attempt's findings meets it.
	earlierFindingsAppend(t, e, "broken", 1, `5`)
	if _, err := e.p.Store.AppendEvent(context.Background(), "task-landed", "", "broken", map[string]any{"commit": "abc"}); err != nil {
		t.Fatal(err)
	}
	earlierFindingsAppend(t, e, "broken", 1, `[{"source":"verifier","issue":"fine"}]`)
	requestsSendBack(t, e, "broken", 1, prompt.Finding{Source: "operator", Issue: "say hello there"})
	_, err := e.p.Run(context.Background(), "broken")
	if err == nil || !strings.Contains(err.Error(), "broken") || !strings.Contains(err.Error(), "earlier findings") && !strings.Contains(err.Error(), "attempt-findings event") {
		t.Fatalf("second run error = %v; want the decode failure naming broken\n%s", err, e.out)
	}
	if ip := prompts(e.fake, runner.RoleImplementer); len(ip) != 1 {
		t.Fatalf("implementer prompts = %d, want only the first attempt's\n%s", len(ip), e.out)
	}
}
