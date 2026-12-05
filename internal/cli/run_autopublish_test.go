package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// chainScript is the fake script of the chain plan as g2: a writes a.txt (aBody), b writes b.txt.
func chainScript(aBody string) string {
	return `{"tasks": {
  "g2/a": ` + taskSteps(`{"a.txt": "`+aBody+`\n"}`) + `,
  "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `
}}`
}

// autoPublishRepo makes a repo with the config publishCfg (e.g. `publish = "auto"`) and the
// chain plan approved as g2 (b depends on a). With remote it adds a bare remote and returns it.
func autoPublishRepo(t *testing.T, publishCfg string, remote bool) (root, bare string) {
	t.Helper()
	root = goalRepo(t, chainScript("a"), publishCfg)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if remote {
		bare = addRemote(t, root)
	}
	return root, bare
}

func TestRunAutoPublishPublishesRootAndQueuesOrStacksDependent(t *testing.T) {
	t.Parallel()
	root, bare := autoPublishRepo(t, `publish = "auto"`, true)
	r := groupBRun(t, root, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	if !strings.Contains(r.stdout, "published g2/a as review/g2/a (draft PR)") {
		t.Errorf("output does not report a's publish:\n%s", r.stdout)
	}
	s := openTestStore(t, root)
	ctx := context.Background()
	a, _ := s.GetTask(ctx, "g2/a")
	if a.Status != store.TaskPublished {
		t.Fatalf("g2/a = %s (%s), want published\n%s", a.Status, a.Reason, r.stdout)
	}
	refs := remoteRefs(t, bare)
	if _, ok := refs["refs/heads/review/g2/a"]; !ok {
		t.Errorf("remote has no review/g2/a: %v", refs)
	}
	b, _ := s.GetTask(ctx, "g2/b")
	switch b.Status {
	case store.TaskPublished:
		if !strings.Contains(r.stdout, "published g2/b as review/g2/b (draft PR)") {
			t.Errorf("output does not report b's publish:\n%s", r.stdout)
		}
		if _, ok := refs["refs/heads/review/g2/b"]; !ok {
			t.Errorf("b is published but the remote has no review/g2/b: %v", refs)
		}
	case store.TaskVerified:
		if !b.Approved || !strings.Contains(r.stdout, "queued g2/b; publishes when") {
			t.Errorf("b = verified approved %v, want approved and queued with a reason:\n%s", b.Approved, r.stdout)
		}
	default:
		t.Errorf("g2/b = %s (%s), want published or verified and queued\n%s", b.Status, b.Reason, r.stdout)
	}
	if !strings.Contains(r.stdout, "Done: all tasks are published or queued to publish") {
		t.Errorf("summary does not say the tasks are published or queued:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "Done: all tasks are verified") {
		t.Errorf("summary still says the tasks are only verified:\n%s", r.stdout)
	}
}

func TestRunAutoPublishManualLeavesTasksVerified(t *testing.T) {
	t.Parallel()
	root, bare := autoPublishRepo(t, `publish = "manual"`, true)
	r := groupBRun(t, root, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	s := openTestStore(t, root)
	for _, id := range []string{"g2/a", "g2/b"} {
		tk, _ := s.GetTask(context.Background(), id)
		if tk.Status != store.TaskVerified || tk.Approved {
			t.Errorf("%s = %s approved %v, want verified and unapproved", id, tk.Status, tk.Approved)
		}
	}
	for ref := range remoteRefs(t, bare) {
		if strings.HasPrefix(ref, "refs/heads/review/") {
			t.Errorf("manual run published %s", ref)
		}
	}
	if !strings.Contains(r.stdout, "Done: all tasks are verified, on branches mill/g2/*.") {
		t.Errorf("summary:\n%s", r.stdout)
	}
}

func TestRunAutoPublishWithoutRemoteKeepsTasksApprovedAndNotes(t *testing.T) {
	t.Parallel()
	root, _ := autoPublishRepo(t, `publish = "auto"`, false)
	r := groupBRun(t, root, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	s := openTestStore(t, root)
	for _, id := range []string{"g2/a", "g2/b"} {
		tk, _ := s.GetTask(context.Background(), id)
		if tk.Status != store.TaskVerified || !tk.Approved {
			t.Errorf("%s = %s approved %v, want verified and approved", id, tk.Status, tk.Approved)
		}
	}
	if !strings.Contains(r.stdout, "g2/a: approved; it stays queued until a remote is set") {
		t.Errorf("output has no note about the missing remote:\n%s", r.stdout)
	}
}

func TestRunAutoPublishRepublishesTaskSentBack(t *testing.T) {
	t.Parallel()
	root, bare := autoPublishRepo(t, `publish = "auto"`, true)
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	first := remoteRefs(t, bare)["refs/heads/review/g2/a"]
	if first == "" {
		t.Fatal("g2/a was not published by the first run")
	}
	if r := run(t, root, nil, "review", "changes", "g2/a", "-m", "Change a."); r.code != ExitOK {
		t.Fatalf("changes: %+v", r)
	}
	// The second run gets a fresh fake runner: give the implementer a different a.txt.
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(chainScript("a2")), 0o644); err != nil {
		t.Fatal(err)
	}
	r := groupBRun(t, root, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("rerun: %+v", r)
	}
	if !strings.Contains(r.stdout, "published g2/a as review/g2/a (draft PR)") {
		t.Errorf("rerun does not report a's republish:\n%s", r.stdout)
	}
	s := openTestStore(t, root)
	a, _ := s.GetTask(context.Background(), "g2/a")
	if a.Status != store.TaskPublished {
		t.Fatalf("g2/a = %s (%s), want published", a.Status, a.Reason)
	}
	if again := remoteRefs(t, bare)["refs/heads/review/g2/a"]; again == first {
		t.Errorf("review/g2/a still at %s after the rerun", first)
	}
}

// pairPlan has two independent tasks; the check fails only where both files exist, so a
// combined check of the two fails while each task's own gate passes.
const pairPlan = `{
  "goal": "Pair",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write b.txt", "acceptance": ["b.txt exists"],
     "checks": ["test -f b.txt"], "owns": ["b.txt"], "depends_on": [], "size": "S"}
  ]
}`

func TestRunAutoPublishRunsNoCombinedCheck(t *testing.T) {
	t.Parallel()
	script := `{"tasks": {
  "g2/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g2/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `
}}`
	root := goalRepo(t, script, `publish = "auto"`)
	cfgPath := project.PathsAt(root).Config
	cfg, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg = []byte(strings.Replace(string(cfg), `check_cmd = "true"`, `check_cmd = "! test -f a.txt || ! test -f b.txt"`, 1))
	if err := os.WriteFile(cfgPath, cfg, 0o644); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, pairPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	bare := addRemote(t, root)
	r := groupBRun(t, root, "run", "g2")
	if r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	refs := remoteRefs(t, bare)
	s := openTestStore(t, root)
	for _, id := range []string{"g2/a", "g2/b"} {
		tk, _ := s.GetTask(context.Background(), id)
		if tk.Status != store.TaskPublished {
			t.Errorf("%s = %s (%s), want published without a combined check\n%s", id, tk.Status, tk.Reason, r.stdout)
		}
		if _, ok := refs["refs/heads/review/"+id]; !ok {
			t.Errorf("remote has no review/%s", id)
		}
	}
}
