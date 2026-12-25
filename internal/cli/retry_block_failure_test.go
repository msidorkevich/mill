package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

const (
	rbfcTask  = "g1/a"
	rbfcTest  = "TestMergeOrderShowsWaitsFor"
	rbfcFails = "make check"
)

// rbfcRepo is a repository whose check_cmd appends "set" or "unset" to the file gate.log in
// gateDir (outside every worktree), by whether MILL_GATE_CHANGED_FILES is set.
type rbfcRepo struct {
	root, gateDir string
	s             *store.Store
}

func rbfcNew(t *testing.T) rbfcRepo {
	t.Helper()
	ctx := context.Background()
	gateDir := t.TempDir()
	script := filepath.Join(gateDir, "gate.sh")
	src := `if [ -n "${MILL_GATE_CHANGED_FILES+x}" ]; then echo set; else echo unset; fi >> '` + filepath.Join(gateDir, "gate.log") + "'\n"
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	root := gitRepo(t)
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "sh ` + script + `"
max_attempts = 2
publish = "manual"
worktree_root = "` + t.TempDir() + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	r := rbfcRepo{root: root, gateDir: gateDir}
	r.script(t, filepath.Join(gateDir, "first.prompt.md"))
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	pl := `{"goal": "G", "assumptions": [], "tasks": [` + strings.Replace(flakyRetryTask, "ID", "a", 1) + `]}`
	if r := run(t, root, nil, "plan", "--file", writePlan(t, pl)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("plan approve: %+v", r)
	}
	r.s = openTestStore(t, root)
	return r
}

// script gives each role steps for one run: the implementer writes a.txt and saves the prompt
// it was given to savePrompt (the fake runner writes no implementer.prompt.md), the verifier passes.
func (r rbfcRepo) script(t *testing.T, savePrompt string) {
	t.Helper()
	impl := `{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "one\n"}, "save_prompt": ` + strconv.Quote(savePrompt) + `}`
	body := `{"implementer": [` + impl + `], "verifier": [` + flakyRetryPass + `]}`
	if err := os.WriteFile(filepath.Join(r.root, "script.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gateLog is what each gate run so far saw: "set" or "unset".
func (r rbfcRepo) gateLog(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(r.gateDir, "gate.log"))
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// retryPrompt is where the retried attempt saves its implementer prompt.
func (r rbfcRepo) retryPrompt() string { return filepath.Join(r.gateDir, "retry.prompt.md") }

// verifyThenBlock runs g1 to verified, then records the sync gate failure of g152 and blocks the task
// as the syncer does.
func (r rbfcRepo) verifyThenBlock(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if res := groupBRun(t, r.root, "run", "g1"); res.code != ExitOK {
		t.Fatalf("run: %+v", res)
	}
	tk, err := r.s.GetTask(ctx, rbfcTask)
	if err != nil || tk.Status != store.TaskVerified {
		t.Fatalf("%s = %+v (%v), want verified", rbfcTask, tk, err)
	}
	br, err := r.s.GetBranch(ctx, rbfcTask)
	if err != nil {
		t.Fatal(err)
	}
	res := gate.Result{Commands: []gate.CmdResult{{Cmd: rbfcFails, Exit: 2,
		Tail:  "--- FAIL: " + rbfcTest,
		Tests: &gate.TestReport{Failed: []gate.TestCase{{Name: rbfcTest}}}}}}
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	d := store.TaskGateData{Attempt: 1, Head: br.HeadSHA, Sync: true, Result: raw}
	if _, err := r.s.AppendEvent(ctx, "task-gate", "", rbfcTask, d); err != nil {
		t.Fatal(err)
	}
	if err := r.s.SetTaskStatus(ctx, rbfcTask, store.TaskBlocked, "", "the sync gate failed"); err != nil {
		t.Fatal(err)
	}
	if n := len(r.gateLog(t)); n != 1 {
		t.Fatalf("gate ran %d times before the block, want 1", n)
	}
}

// wantRetried checks the new attempt's prompt, its unscoped gate and the task's status.
func (r rbfcRepo) wantRetried(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(r.retryPrompt())
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{rbfcFails, rbfcTest} {
		if !strings.Contains(string(b), want) {
			t.Errorf("new attempt's prompt lacks %q:\n%s", want, b)
		}
	}
	log := r.gateLog(t)
	if len(log) != 2 || log[1] != "unset" {
		t.Errorf("gate runs saw MILL_GATE_CHANGED_FILES as %v, want the retried attempt's run unset", log)
	}
	tk, err := r.s.GetTask(context.Background(), rbfcTask)
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified {
		t.Errorf("%s = %s (%s), want verified", rbfcTask, tk.Status, tk.Reason)
	}
}

func TestRetryBlockedRunGivesSyncBlockFailure(t *testing.T) {
	t.Parallel()
	r := rbfcNew(t)
	r.verifyThenBlock(t)
	r.script(t, r.retryPrompt())
	if res := groupBRun(t, r.root, "run", "g1", "--retry-blocked"); res.code != ExitOK {
		t.Fatalf("run --retry-blocked: %+v", res)
	}
	r.wantRetried(t)
}

func TestRetryTaskRetryThenRunGivesSyncBlockFailure(t *testing.T) {
	t.Parallel()
	r := rbfcNew(t)
	r.verifyThenBlock(t)
	r.script(t, r.retryPrompt())
	if res := run(t, r.root, nil, "task", "retry", rbfcTask); res.code != ExitOK {
		t.Fatalf("task retry: %+v", res)
	}
	if res := groupBRun(t, r.root, "run", "g1"); res.code != ExitOK {
		t.Fatalf("run: %+v", res)
	}
	r.wantRetried(t)
}
