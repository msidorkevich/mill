package cli

import (
	"context"
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runner/testdata"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests run the implementer on opencode (a fake opencode executable replaying a
// recorded event stream) and every other role on the fake runner.

const rprModel = "opencode/glm-5.3"

// rprPlan has one task that appends to a.txt.
const rprPlan = `{
  "goal": "Runner per role",
  "assumptions": [],
  "tasks": [
    {"id": "edit", "title": "Edit", "kind": "implement", "spec": "append world to a.txt", "acceptance": ["a.txt has world"],
     "checks": ["grep -q world a.txt"], "owns": ["a.txt"], "size": "S", "complexity": "low",
     "complexity_reason": "one line", "depends_on": []}
  ]
}`

// rprFakeOpencode writes an opencode executable that appends a line to a.txt in its working
// directory and replays the recorded edit stream, whose final answer gets the fields the
// implementer schema requires: notes and needs_decision.
func rprFakeOpencode(t *testing.T) string {
	t.Helper()
	raw, err := fs.ReadFile(testdata.FS, "opencode/v2.4.1-edit.jsonl")
	if err != nil {
		t.Fatal(err)
	}
	old := `\"files_changed\": [\"a.txt\"]}`
	if !strings.Contains(string(raw), old) {
		t.Fatalf("the edit fixture has no final answer %s", old)
	}
	fixture := strings.Replace(string(raw), old, `\"files_changed\": [\"a.txt\"], \"notes\": \"\", \"needs_decision\": false}`, 1)
	dir := t.TempDir()
	fp := filepath.Join(dir, "stream.jsonl")
	if err := os.WriteFile(fp, []byte(fixture), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "opencode")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 2.4.1; exit 0; fi\necho world >> a.txt\ncat "+testenv.Quote(fp)+"\n"))
	return bin
}

// rprVerdict is a fake verifier step; "fail" carries one finding.
func rprVerdict(verdict string) string {
	findings := `[]`
	if verdict == "fail" {
		findings = `[{"file": "a.txt", "line": 1, "issue": "needs another line"}]`
	}
	return `{"output": {"verdict": "` + verdict + `", "summary": "review", "findings": ` + findings + `}}`
}

// rprRepo makes an initialized repo whose implementer runs on the fake opencode and whose other
// roles run on the fake runner, with the verifier failing the first attempt.
func rprRepo(t *testing.T) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 3
worktree_root = "` + t.TempDir() + `"
[host]
kind = "exec"
[runner]
kind = "fake"
fake_script = "script.json"
[runner.roles]
implementer = "opencode"
[runner.opencode]
bin = "` + rprFakeOpencode(t) + `"
[runner.opencode.models]
implementer = "` + rprModel + `"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	script := `{"verifier": [` + rprVerdict("fail") + `, ` + rprVerdict("pass") + `]}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestRunnerPerRoleOpencodeImplementerKeepsItsModelOnEveryAttempt(t *testing.T) {
	t.Parallel()
	root := rprRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rprPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	rr := run(t, root, nil, "run", "g1")
	if rr.code != ExitOK {
		t.Fatalf("run: %+v", rr)
	}
	logged := 0
	for _, line := range strings.Split(rr.stdout, "\n") {
		if strings.HasPrefix(line, "g1/edit a") && strings.Contains(line, " implementer opencode:"+rprModel+" ok ") {
			logged++
		}
	}
	if logged != 2 {
		t.Errorf("the run log has %d implementer lines, want 2:\n%s", logged, rr.stdout)
	}

	v := modelsE2EShowTask(t, root, "g1/edit")
	if v.Task.Status != store.TaskVerified {
		t.Fatalf("g1/edit status = %q, want %q; attempts %+v", v.Task.Status, store.TaskVerified, v.Attempts)
	}
	// The verifier failed attempt 1, yet attempt 2 runs on the same opencode model: no escalation.
	modelsE2EWantModel(t, v, "g1/edit", store.RoleImplementer, 1, rprModel, "opencode model for implementer")
	modelsE2EWantModel(t, v, "g1/edit", store.RoleImplementer, 2, rprModel, "opencode model for implementer")
	// The verifier stays on claude's mapping: the floor, since the implementer is untiered.
	modelsE2EWantModel(t, v, "g1/edit", "verifier", 1, "sonnet", "verifier floor sonnet (implementer on opencode)")
	if a := modelsE2EAttempt(t, v, "g1/edit", store.RoleImplementer, 1); a.Usage.CostUSD <= 0 {
		t.Errorf("implementer attempt 1 cost = %v, want the replayed opencode cost", a.Usage.CostUSD)
	}

	r := run(t, root, nil, "task", "show", "g1/edit")
	if r.code != ExitOK {
		t.Fatalf("task show: %+v", r)
	}
	if !strings.Contains(r.stdout, "model     "+rprModel+" (opencode model for implementer)") {
		t.Errorf("task show does not name the next opencode model:\n%s", r.stdout)
	}
	implRows := 0
	for _, line := range strings.Split(r.stdout, "\n") {
		f := strings.Fields(line)
		if len(f) >= 3 && f[1] == store.RoleImplementer {
			implRows++
			if f[2] != rprModel {
				t.Errorf("task show attempt row names model %q, want %q: %s", f[2], rprModel, line)
			}
		}
	}
	if implRows != 2 {
		t.Errorf("task show lists %d implementer attempts, want 2:\n%s", implRows, r.stdout)
	}
}

func TestRunnerPerRoleTaskShowNamesTheOpencodeModelBeforeAnyAttempt(t *testing.T) {
	t.Parallel()
	root := rprRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, rprPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	// Before any attempt, task show names the opencode model, not the S/low mapping.
	r := run(t, root, nil, "task", "show", "g1/edit")
	if r.code != ExitOK {
		t.Fatalf("task show: %+v", r)
	}
	if !strings.Contains(r.stdout, "model     "+rprModel+" (opencode model for implementer)") {
		t.Errorf("task show does not name the opencode model:\n%s", r.stdout)
	}
}

// rprPlannerOpencode writes an opencode executable whose final answer is rprPlan.
func rprPlannerOpencode(t *testing.T) string {
	t.Helper()
	text, err := json.Marshal(map[string]any{"type": "text", "part": map[string]any{"type": "text", "text": rprPlan}})
	if err != nil {
		t.Fatal(err)
	}
	finish := `{"type":"step_finish","part":{"type":"step-finish","reason":"stop","cost":0.001,"tokens":{"input":10,"output":20,"reasoning":0,"cache":{"read":0,"write":0}}}}`
	dir := t.TempDir()
	fp := filepath.Join(dir, "stream.jsonl")
	if err := os.WriteFile(fp, []byte(string(text)+"\n"+finish+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "opencode")
	testenv.WriteExecutable(t, bin, []byte("#!/bin/sh\nif [ \"$1\" = --version ]; then echo 2.4.1; exit 0; fi\ncat "+testenv.Quote(fp)+"\n"))
	return bin
}

func TestRunnerPerRolePlannerOnOpencodeRunsItsModel(t *testing.T) {
	t.Parallel()
	root := gitRepo(t)
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
worktree_root = "` + t.TempDir() + `"
[host]
kind = "exec"
[runner]
kind = "fake"
fake_script = "script.json"
[runner.roles]
planner = "opencode"
[runner.opencode]
bin = "` + rprPlannerOpencode(t) + `"
[runner.opencode.models]
planner = "` + rprModel + `"
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(`{}`), 0o644); err != nil {
		t.Fatal(err)
	}
	// The planner runs on opencode with its configured model and its plan becomes a draft goal.
	r := run(t, root, nil, "plan", "Runner per role")
	if r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if !strings.Contains(r.stdout, "Planning (model "+rprModel+", opencode model for planner,") {
		t.Errorf("plan does not name the planner's opencode model:\n%s", r.stdout)
	}
	if r := run(t, root, nil, "goal", "list"); !strings.Contains(r.stdout, "draft") {
		t.Errorf("no draft goal after planning on opencode: %+v", r)
	}
}
