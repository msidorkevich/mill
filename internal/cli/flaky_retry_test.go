package cli

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

const (
	flakyRetryPass    = `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	flakyRetryLogLine = " without the implementer after a flaky gate"
	flakyRetryTask    = `{"id": "ID", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
  "checks": ["test -f a.txt"], "owns": [], "depends_on": [], "size": "S"}`
)

// flakyRetryFiles is an implementer step writing body to a.txt.
func flakyRetryFiles(body string) string {
	return `{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": ` + strconv.Quote(body) + `}}`
}

// flakyRetryRepo is a repository whose check_cmd fails while the file "marker" is missing in
// gateDir, which it creates, and while "real" is there and a.txt does not say "fixed". It
// notes each commit it runs at in the file "heads".
type flakyRetryRepo struct {
	root, gateDir string
	s             *store.Store
}

func newFlakyRetryRepo(t *testing.T) flakyRetryRepo {
	t.Helper()
	dir := t.TempDir()
	script := filepath.Join(dir, "gate.sh")
	src := `d='` + dir + `'
git rev-parse HEAD >> "$d/heads"
[ -f "$d/real" ] && [ -f a.txt ] && ! grep -q fixed a.txt && echo "--- FAIL: TestReal_$(cat a.txt) (0.00s)" && exit 1
[ -f "$d/marker" ] && exit 0
touch "$d/marker"
exit 1
`
	if err := os.WriteFile(script, []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	root := gitRepo(t)
	ctx := context.Background()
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
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	return flakyRetryRepo{root: root, gateDir: dir, s: openTestStore(t, root)}
}

// script sets the steps of the next run's agents, by role; a role without steps fails.
func (e flakyRetryRepo) script(t *testing.T, implementer, verifier, resolver string) {
	t.Helper()
	body := `{"implementer": [` + implementer + `], "verifier": [` + verifier + `], "resolver": [` + resolver + `]}`
	if err := os.WriteFile(filepath.Join(e.root, "script.json"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (e flakyRetryRepo) task(t *testing.T, id string) store.Task {
	t.Helper()
	tk, err := e.s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

// wantBlocked checks that g1/a is blocked by a flaky gate and that one goal fixes it.
func (e flakyRetryRepo) wantBlocked(t *testing.T, out string) {
	t.Helper()
	goals, err := e.s.ListGoals(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(goals) != 2 || goals[1].ID != "g2" {
		t.Fatalf("goals = %+v, want g1 and its fix g2", goals)
	}
	tk := e.task(t, "g1/a")
	if tk.Status != store.TaskBlocked || tk.Phase != store.PhaseGate || !strings.Contains(tk.Reason, "its fix is proposed as g2;") {
		t.Fatalf("g1/a = %s in %q (%s), want blocked in gate naming g2\n%s", tk.Status, tk.Phase, tk.Reason, out)
	}
}

// newFlakyRetryGoal is a repository with g1/a blocked by a flaky gate.
func newFlakyRetryGoal(t *testing.T) flakyRetryRepo {
	t.Helper()
	e := newFlakyRetryRepo(t)
	pl := `{"goal": "G", "assumptions": [], "tasks": [` + strings.Replace(flakyRetryTask, "ID", "a", 1) + `]}`
	if r := run(t, e.root, nil, "plan", "--file", writePlan(t, pl)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, e.root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	e.script(t, flakyRetryFiles("one\n"), "", "")
	r := groupBRun(t, e.root, "run", "g1")
	if r.code != ExitNotVerified {
		t.Fatalf("run: %+v", r)
	}
	e.wantBlocked(t, r.stdout)
	return e
}

// remove removes the gate's file name.
func (e flakyRetryRepo) remove(t *testing.T, name string) {
	t.Helper()
	if err := os.Remove(filepath.Join(e.gateDir, name)); err != nil {
		t.Fatal(err)
	}
}

// flakyRetryWays are the two ways to retry g1/a.
var flakyRetryWays = map[string]func(t *testing.T, e flakyRetryRepo) result{
	"task retry": func(t *testing.T, e flakyRetryRepo) result {
		if r := groupBRun(t, e.root, "task", "retry", "g1/a"); r.code != ExitOK {
			t.Fatalf("task retry: %+v", r)
		}
		return groupBRun(t, e.root, "run", "g1")
	},
	"retry-blocked": func(t *testing.T, e flakyRetryRepo) result {
		return groupBRun(t, e.root, "run", "g1", "--retry-blocked")
	},
}

// flakyRetryEach runs test for each way of retrying.
func flakyRetryEach(t *testing.T, test func(t *testing.T, retry func(*testing.T, flakyRetryRepo) result)) {
	for name, retry := range flakyRetryWays {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			test(t, retry)
		})
	}
}

// wantMoved checks that g1/a's branch contains tip and that the gate never ran at tip itself.
func (e flakyRetryRepo) wantMoved(t *testing.T, tip, out string) {
	t.Helper()
	br, err := e.s.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	gitC(t, e.root, "merge-base", "--is-ancestor", tip, br.Name) // fails the test when it is not
	heads, err := os.ReadFile(filepath.Join(e.gateDir, "heads"))
	if err != nil {
		t.Fatal(err)
	}
	if slices.Contains(strings.Fields(string(heads)), tip) {
		t.Errorf("the gate ran on the starting point %s\n%s", tip, out)
	}
	if strings.Contains(out, "starting point") {
		t.Errorf("output speaks of the starting point:\n%s", out)
	}
	if !strings.Contains(out, flakyRetryLogLine) {
		t.Errorf("output lacks %q:\n%s", flakyRetryLogLine, out)
	}
}

func TestFlakyRetryChecksTheHeadOnTheNewBaseWithoutTheImplementer(t *testing.T) {
	t.Parallel()
	flakyRetryEach(t, func(t *testing.T, retry func(*testing.T, flakyRetryRepo) result) {
		e := newFlakyRetryGoal(t)
		tip := commitOnMain(t, e.root, "other.txt", "x\n")
		e.script(t, "", flakyRetryPass, "")
		r := retry(t, e)
		if tk := e.task(t, "g1/a"); r.code != ExitOK || tk.Status != store.TaskVerified {
			t.Fatalf("g1/a = %s (%s), want verified: %+v", tk.Status, tk.Reason, r)
		}
		e.wantMoved(t, tip, r.stdout)
		if n := rebaseResolveRoles(t, e.s, "g1/a"); n["implementer"] != 1 || n["verifier"] != 1 {
			t.Errorf("attempts by role = %v, want one implementer and one verifier", n)
		}
	})
}

func TestFlakyRetryBlocksAgainOnTheSameGoalWhileTheGateIsFlaky(t *testing.T) {
	t.Parallel()
	flakyRetryEach(t, func(t *testing.T, retry func(*testing.T, flakyRetryRepo) result) {
		e := newFlakyRetryGoal(t)
		for _, name := range []string{"other.txt", "more.txt"} {
			tip := commitOnMain(t, e.root, name, "x\n")
			e.script(t, "", "", "")
			e.remove(t, "marker")
			r := retry(t, e)
			if r.code != ExitNotVerified {
				t.Fatalf("retry: %+v", r)
			}
			e.wantBlocked(t, r.stdout)
			e.wantMoved(t, tip, r.stdout)
			if n := rebaseResolveRoles(t, e.s, "g1/a"); n["implementer"] != 1 || n["verifier"] != 0 {
				t.Errorf("attempts by role = %v, want one implementer", n)
			}
		}
	})
}

func TestFlakyRetryWithARealFailureRunsTheImplementerWithAllAttempts(t *testing.T) {
	t.Parallel()
	flakyRetryEach(t, func(t *testing.T, retry func(*testing.T, flakyRetryRepo) result) {
		e := newFlakyRetryGoal(t)
		tip := commitOnMain(t, e.root, "other.txt", "x\n")
		if err := os.WriteFile(filepath.Join(e.gateDir, "real"), nil, 0o644); err != nil {
			t.Fatal(err)
		}
		// max_attempts is 2 and only the second implementer fixes it.
		e.script(t, flakyRetryFiles("two\n")+","+flakyRetryFiles("fixed\n"), flakyRetryPass, "")
		r := retry(t, e)
		if tk := e.task(t, "g1/a"); r.code != ExitOK || tk.Status != store.TaskVerified {
			t.Fatalf("g1/a = %s (%s), want verified: %+v", tk.Status, tk.Reason, r)
		}
		br, err := e.s.GetBranch(context.Background(), "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		gitC(t, e.root, "merge-base", "--is-ancestor", tip, br.Name)
		if n := rebaseResolveRoles(t, e.s, "g1/a"); n["implementer"] != 3 {
			t.Errorf("attempts by role = %v, want three implementers", n)
		}
		// The findings the first of them started with come from the gate-only attempt.
		evs, err := e.s.TaskEvents(context.Background(), "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, ev := range evs {
			if ev.Kind == "attempt-findings" && strings.Contains(string(ev.Data), "TestReal_") {
				n++
			}
		}
		if n != 2 {
			t.Errorf("%d findings of the real failure, want 2 (the gate-only attempt, the first implementer's)", n)
		}
	})
}

func TestFlakyRetryConflictBlocksAndTheNextRetryMovesItAgain(t *testing.T) {
	t.Parallel()
	flakyRetryEach(t, func(t *testing.T, retry func(*testing.T, flakyRetryRepo) result) {
		e := newFlakyRetryGoal(t)
		tip := commitOnMain(t, e.root, "a.txt", "main\n")
		e.script(t, "", "", `{"error": "cannot merge them"}`)
		r := retry(t, e)
		tk := e.task(t, "g1/a")
		if r.code != ExitNotVerified || tk.Status != store.TaskBlocked || tk.Phase != store.PhaseGate ||
			!strings.Contains(tk.Reason, "moving g1/a onto main before the retry failed") || !strings.Contains(tk.Reason, "cannot merge them") {
			t.Fatalf("g1/a = %s in %q (%s), want blocked by the move: %+v", tk.Status, tk.Phase, tk.Reason, r)
		}
		if strings.Contains(r.stdout, "g1/a: started") {
			t.Errorf("g1/a started:\n%s", r.stdout)
		}

		// The resolver succeeds now; its resolution's gate and verifier are no attempt.
		e.script(t, "", flakyRetryPass+","+flakyRetryPass, `{"output": {"summary": "both", "resolved": []}, "files": {"a.txt": "main\none\n"}}`)
		r = retry(t, e)
		if tk := e.task(t, "g1/a"); r.code != ExitOK || tk.Status != store.TaskVerified {
			t.Fatalf("g1/a = %s (%s), want verified: %+v", tk.Status, tk.Reason, r)
		}
		e.wantMoved(t, tip, r.stdout)
		if n := rebaseResolveRoles(t, e.s, "g1/a"); n["implementer"] != 1 || n["resolver"] != 2 || n["verifier"] != 2 {
			t.Errorf("attempts by role = %v, want one implementer, two resolvers and two verifiers", n)
		}
	})
}

func TestFlakyRetryOfATaskWithoutAGoalStartsWithTheGate(t *testing.T) {
	t.Parallel()
	e := newFlakyRetryRepo(t)
	file := writeFile(t, strings.Replace(flakyRetryTask, "ID", "solo", 1))
	e.script(t, flakyRetryFiles("one\n"), "", "")
	if r := groupBRun(t, e.root, "task", "run", "--file", file); r.code != ExitNotVerified {
		t.Fatalf("task run: %+v", r)
	}
	e.script(t, "", flakyRetryPass, "")
	r := groupBRun(t, e.root, "task", "run", "--file", file, "--retry")
	if tk := e.task(t, "solo"); r.code != ExitOK || tk.Status != store.TaskVerified || !strings.Contains(r.stdout, flakyRetryLogLine) {
		t.Fatalf("solo = %s (%s), want verified after a gate-only attempt: %+v", tk.Status, tk.Reason, r)
	}
	if n := rebaseResolveRoles(t, e.s, "solo"); n["implementer"] != 1 {
		t.Errorf("attempts by role = %v, want one implementer", n)
	}
}
