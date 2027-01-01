//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

const evsFinding = "clash.txt lost main's line in the resolution"

const evsPlan = `{
  "goal": "Send back",
  "assumptions": [],
  "tasks": [
    {"id": "s", "title": "S", "kind": "implement", "spec": "write clash.txt", "acceptance": ["clash.txt exists"],
     "checks": ["test -f clash.txt"], "owns": [], "depends_on": [], "size": "S"}
  ]
}`

// evsSetTaskScript replaces task id's fake script. Each mill command starts the fake runner
// afresh, so the next command plays these steps from the first.
func evsSetTaskScript(t *testing.T, root, id, steps string) {
	t.Helper()
	path := filepath.Join(root, "script.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var script map[string]map[string]json.RawMessage
	if err := json.Unmarshal(data, &script); err != nil {
		t.Fatal(err)
	}
	script["tasks"][id] = json.RawMessage(steps)
	if data, err = json.Marshal(script); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// evsRepo runs goal g2 with the one task g2/s, which writes clash.txt, to verified.
func evsRepo(t *testing.T) string {
	t.Helper()
	script := `{"tasks": {"g2/s": ` + taskSteps(`{"clash.txt": "task\n"}`) + `}}`
	root := goalRepo(t, script, "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, evsPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if tk, _ := openTestStore(t, root).GetTask(context.Background(), "g2/s"); tk.Status != store.TaskVerified {
		t.Fatalf("g2/s = %s (%s), want verified", tk.Status, tk.Reason)
	}
	return root
}

// evsFindings returns the issues of g2/s's recorded attempt findings.
func evsFindings(t *testing.T, s *store.Store) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), "g2/s")
	if err != nil {
		t.Fatal(err)
	}
	var issues []string
	for _, e := range evs {
		if e.Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Findings []struct {
				Issue string `json:"issue"`
			} `json:"findings"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		for _, f := range d.Findings {
			issues = append(issues, f.Issue)
		}
	}
	return issues
}

func TestE2EVerifierSendBackAfterRebaseResolutionFails(t *testing.T) {
	t.Parallel()
	root := evsRepo(t)
	setStatus(t, root, "g2/s", store.TaskBlocked)
	commitOnMain(t, root, "clash.txt", "main\n")
	saved := filepath.Join(t.TempDir(), "prompt")
	// The resolver resolves; the verifier then rejects the resolution.
	evsSetTaskScript(t, root, "g2/s", `{
  "resolver": [{"output": {"summary": "kept both sides", "resolved": []}, "files": {"clash.txt": "main\ntask\n"}}],
  "verifier": [{"output": {"verdict": "fail", "summary": "rejected", "findings": [{"source": "verifier", "file": "clash.txt", "issue": `+strconv.Quote(evsFinding)+`}]}}]}`)

	r := groupBRun(t, root, "task", "rebase", "g2/s")
	if strings.Contains(r.stdout+r.stderr, "failed at the verifier") {
		t.Errorf("rebase still reports a verifier failure as a block: %+v", r)
	}
	s := openTestStore(t, root)
	tk, _ := s.GetTask(context.Background(), "g2/s")
	if tk.Status != store.TaskPending {
		t.Fatalf("g2/s = %s (%s) after the rebase, want pending: %+v", tk.Status, tk.Reason, r)
	}
	if got := evsFindings(t, s); !slices.Contains(got, evsFinding) {
		t.Fatalf("findings = %q, want the verifier's %q", got, evsFinding)
	}

	impl := `{"save_prompt": ` + strconv.Quote(saved) + `, "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"clash.txt": "main\ntask\nfixed\n"}}`
	// The attempt rebases onto the moved base before its gate, as one squashed commit.
	evsSetTaskScript(t, root, "g2/s", `{"implementer": [`+impl+`],
  "resolver": [{"output": {"summary": "kept both sides", "resolved": []}, "files": {"clash.txt": "main\ntask\nfixed\n"}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`)
	if r = groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	prompt, err := os.ReadFile(saved)
	if err != nil {
		t.Fatalf("the implementer did not run after the send-back: %v\n%s", err, r.stdout)
	}
	if !strings.Contains(string(prompt), evsFinding) {
		t.Errorf("the implementer's prompt lacks the verifier's finding %q:\n%s", evsFinding, prompt)
	}
	if tk, _ = s.GetTask(context.Background(), "g2/s"); tk.Status != store.TaskVerified {
		t.Errorf("g2/s = %s (%s) after the run, want verified", tk.Status, tk.Reason)
	}
}

func TestE2EVerifierSendBackReviewChangesOnBlockedTask(t *testing.T) {
	t.Parallel()
	root := evsRepo(t)
	setStatus(t, root, "g2/s", store.TaskBlocked)

	r := run(t, root, nil, "review", "changes", "g2/s", "-m", "please handle the clash")
	if r.code != ExitOK {
		t.Fatalf("review changes: %+v", r)
	}
	tk, _ := openTestStore(t, root).GetTask(context.Background(), "g2/s")
	if tk.Status != store.TaskPending {
		t.Errorf("g2/s = %s (%s), want pending", tk.Status, tk.Reason)
	}
}
