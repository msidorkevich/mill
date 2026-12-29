//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// wprPlan is one task that owns a workflow file.
const wprPlan = `{
  "goal": "Workflow",
  "assumptions": [],
  "tasks": [
    {"id": "w", "title": "W", "kind": "implement", "spec": "add the check workflow", "acceptance": ["the workflow exists"],
     "checks": ["test -f .github/workflows/check.yml"], "owns": [".github/workflows/check.yml"], "depends_on": [], "size": "S"}
  ]
}`

// wprHook is the bare origin's pre-receive hook: every push to refs/heads/review/* is counted
// in the file $1 names, and one whose tree differs from main under .github/workflows/ is refused
// with GitHub's message for a token without the workflow permission. Pushes to other refs pass.
const wprHook = `#!/bin/sh
count=%COUNT%
while read old new ref; do
	case "$ref" in
	refs/heads/review/*)
		echo push >> "$count"
		if git diff --name-only refs/heads/main "$new" | grep -q '^\.github/workflows/'; then
			path=$(git diff --name-only refs/heads/main "$new" | grep '^\.github/workflows/' | head -n 1)
			echo "error: GH013: refusing to allow a Personal Access Token to create or update workflow ` + "\\`$path\\`" + ` without ` + "\\`workflow\\`" + ` scope" >&2
			exit 1
		fi
		;;
	esac
done
exit 0
`

// wprRepo makes a repo with publish = "auto", a check_cmd that appends a line to a gate marker
// file, the fake runner writing .github/workflows/check.yml for g1/w, the plan approved as g1, and
// a bare origin with wprHook. It returns the repo, the bare origin, the hook's push count file
// and the gate marker.
func wprRepo(t *testing.T) (root, bare, pushes, gates string) {
	t.Helper()
	root = gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	scratch := t.TempDir()
	pushes = filepath.Join(scratch, "pushes")
	gates = filepath.Join(scratch, "gates")
	cfg := `check_cmd = "echo gate >> '` + gates + `'"
publish = "auto"
max_attempts = 1
max_parallel = 1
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
	script := `{"tasks": {"g1/w": ` + taskSteps(`{".github/workflows/check.yml": "name: check\n"}`) + `}}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", wprPlan)
	bare = addRemote(t, root)
	testenv.WriteExecutable(t, filepath.Join(bare, "hooks", "pre-receive"), []byte(strings.Replace(wprHook, "%COUNT%", "'"+pushes+"'", 1)))
	return root, bare, pushes, gates
}

// wprLines is the number of lines of file path, 0 when it does not exist.
func wprLines(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Count(string(data), "\n")
}

// wprStart starts `mill run g1` with millisecond scheduler, join and wait intervals. The
// returned run's End closes when Run returns.
func wprStart(t *testing.T, root string) *asyncRun {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	sleep := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(ctx, Env{Stdout: stdout, Stderr: stderr, Dir: root, SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll,
			KeepWait: sleep, MergeWait: sleep, CIPollWait: sleep,
			FetchSleep: func(ctx context.Context, _ time.Duration) error { rwSleep(ctx); return ctx.Err() }}, []string{"run", "g1"})
	})
	t.Cleanup(func() {
		cancel()
		r.finish(t)
	})
	return r
}

// wprImplementers is the number of implementer attempts recorded for task id.
func wprImplementers(t *testing.T, s *store.Store, id string) (n int) {
	t.Helper()
	as, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, a := range as {
		if a.Role == "implementer" {
			n++
		}
	}
	return n
}

// wprLandedMethods is the method of every task-landed event of task id.
func wprLandedMethods(t *testing.T, s *store.Store, id string) (methods []string) {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range evs {
		if e.Kind != "task-landed" {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		m, _ := d["method"].(string)
		methods = append(methods, m)
	}
	return methods
}

// wprWay2 is the commands the block reason gives to apply the change to the base by hand.
var wprWay2 = regexp.MustCompile("yourself with `([^`]+)`")

func TestWorkflowPermissionRefusalBlocksOnceAndRetryLandsAfterManualPush(t *testing.T) {
	t.Parallel()
	root, bare, pushes, gates := wprRepo(t)
	s := openTestStore(t, root)
	ctx := context.Background()
	const id = "g1/w"

	// The run gates the task and publishes it; the forge refuses the push of the workflow file.
	r := wprStart(t, root)
	var blocked store.Task
	runwEventuallyUntil(t, "g1/w to be blocked by the refused push", runwOutput(r.stdout, r.stderr), r.ended(), func() bool {
		tk, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		blocked = tk
		return tk.Status == store.TaskBlocked
	})
	r.finish(t)

	if n := wprLines(t, pushes); n != 1 {
		t.Errorf("the forge saw %d pushes of review/g1/w, want exactly 1 (no retry or backoff)\n%s", n, r.stdout)
	}
	for _, want := range []string{"Workflows permission", "mill task retry " + id, ".github/workflows/check.yml"} {
		if !strings.Contains(blocked.Reason, want) {
			t.Errorf("block reason does not name %q: %q", want, blocked.Reason)
		}
	}
	if blocked.PublishBlocked == 0 || !blocked.Approved {
		t.Errorf("g1/w = publish mark %d approved %v, want a publish block that keeps the approval", blocked.PublishBlocked, blocked.Approved)
	}
	if _, ok := remoteRefs(t, bare)["refs/heads/review/"+id]; ok {
		t.Error("review/g1/w is on the forge although its push was refused")
	}
	if n := wprImplementers(t, s, id); n != 1 {
		t.Fatalf("g1/w has %d implementer attempts after the block, want 1 (no new attempt)", n)
	}
	gated := wprLines(t, gates)
	if gated == 0 {
		t.Fatal("the gate never ran before the publish")
	}

	// The operator applies the change to main with the reason's commands; the hook lets it through.
	m := wprWay2.FindStringSubmatch(blocked.Reason)
	if m == nil {
		t.Fatalf("block reason gives no commands to apply the change: %q", blocked.Reason)
	}
	cmd := exec.Command("sh", "-c", m[1])
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%s: %v\n%s", m[1], err, out)
	}
	if out := gitC(t, bare, "ls-tree", "--name-only", "-r", "refs/heads/main"); !strings.Contains(out, ".github/workflows/check.yml") {
		t.Fatalf("main on the forge has no workflow file after the manual push:\n%s", out)
	}

	// mill task retry records a retry request; the run applies it and lands the task as empty.
	if rr := run(t, root, nil, "task", "retry", id); rr.code != ExitOK {
		t.Fatalf("task retry: %+v", rr)
	}
	r2 := wprStart(t, root)
	runwEventuallyUntil(t, "g1/w to land after the retry", runwOutput(r2.stdout, r2.stderr), r2.ended(), func() bool {
		tk, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Status == store.TaskLanded
	})
	r2.finish(t)

	if methods := wprLandedMethods(t, s, id); len(methods) != 1 || methods[0] != publish.MethodEmpty {
		t.Errorf("task-landed methods = %v, want one %q", methods, publish.MethodEmpty)
	}
	if n := wprLines(t, gates); n != gated {
		t.Errorf("the gate ran %d more times after the retry, want none", n-gated)
	}
	if n := wprImplementers(t, s, id); n != 1 {
		t.Errorf("g1/w has %d implementer attempts after the retry, want 1 (no new attempt)", n)
	}
	if n := wprLines(t, pushes); n != 1 {
		t.Errorf("the forge saw %d pushes of review/g1/w after the retry, want still 1", n)
	}
}
