package pipeline

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// stackBase is the Go module every stack test repository starts with: b/b_test.go holds
// TestB and TestB2, a/a_test.go holds TestA.
var stackBase = map[string]string{
	"go.mod":      "module example.com/m\n\ngo 1.22\n",
	"a/a_test.go": "package a\n\nfunc TestA(t *testing.T) {}\n",
	"b/b_test.go": "package b\n\nfunc TestB(t *testing.T) {}\n\nfunc TestB2(t *testing.T) {}\n",
}

// stackGate is a check_cmd that passes once the file pass exists and otherwise fails with go
// test output naming the given failing tests of package example.com/m/<pkg>.
func stackGate(pass, pkg string, tests ...string) string {
	var out strings.Builder
	for _, tc := range tests {
		out.WriteString(`--- FAIL: ` + tc + ` (0.00s)\n`)
	}
	return `test -f ` + pass + ` && exit 0; printf -- '` + out.String() + `FAIL\texample.com/m/` + pkg + `\t0.01s\n'; exit 1`
}

// stackSetup builds an env whose repository holds stackBase, with goal g1 made of gts. The
// check_cmd is check and each run allows maxAttempts implement attempts.
func stackSetup(t *testing.T, check string, maxAttempts int, script runner.Script, gts ...goalTask) *env {
	t.Helper()
	e := setup(t, check, script, func(c *config.Config) { c.OwnsPolicy = "warn"; c.MaxAttempts = maxAttempts })
	stackWriteFiles(t, e.root, stackBase)
	if _, err := gitx.CommitAll(context.Background(), e.root, "go module"); err != nil {
		t.Fatal(err)
	}
	e.ownsDepsGoal(t, gts...)
	return e
}

// stackEvents returns the data of every task-stacked event of task id.
func stackEvents(t *testing.T, e *env, id string) []map[string]any {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != StackedEvent {
			continue
		}
		var d map[string]any
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

// stackList renders a JSON array of strings from an event as "x,y".
func stackList(v any) string {
	items, _ := v.([]any)
	var s []string
	for _, it := range items {
		str, _ := it.(string)
		s = append(s, str)
	}
	return strings.Join(s, ",")
}

// stackAssertTask checks that task id is pending with reason and depends on dep.
func stackAssertTask(t *testing.T, e *env, id, reason, dep string) {
	t.Helper()
	ctx := context.Background()
	task, err := e.p.Store.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if task.Status != store.TaskPending || task.Reason != reason {
		t.Fatalf("%s is %s (%q), want pending (%q)", id, task.Status, task.Reason, reason)
	}
	deps, err := e.p.Store.TaskDeps(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(deps, dep) {
		t.Fatalf("%s depends on %v, want %s among them", id, deps, dep)
	}
}

// stackCalls counts the fake runner's calls for role.
func stackCalls(e *env, role runner.Role) int {
	return len(prompts(e.fake, role))
}

func TestStackOnVerifiedSiblingWhoseTestsFail(t *testing.T) {
	t.Parallel()
	pass := filepath.Join(t.TempDir(), "pass")
	e := stackSetup(t, stackGate(pass, "b", "TestB", "TestB2"), 2, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n"}), impl(map[string]string{"a.txt": "again\n"})},
	},
		goalTask{id: "a", owns: []string{"a.txt", "a/**"}},
		goalTask{id: "b", owns: []string{"b/**"}},
	)
	storetest.SetStatus(t, e.p.Store, "g1/b", store.TaskVerified)
	out := e.run(t, "g1/a")
	reason := "stacked on g1/b: rebasing onto it"
	if out.Status != store.TaskPending || out.Stacked != "g1/b" || out.Reason != reason || out.Attempts != 1 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if n := stackCalls(e, runner.RoleImplementer); n != 1 {
		t.Fatalf("implementer ran %d time(s), want 1: no implement attempt after stacking", n)
	}
	stackAssertTask(t, e, "g1/a", reason, "g1/b")
	evs := stackEvents(t, e, "g1/a")
	if len(evs) != 1 || evs[0]["cause"] != "gate" || evs[0]["sibling"] != "g1/b" || evs[0]["attempt"] != float64(1) ||
		stackList(evs[0]["tests"]) != "TestB,TestB2" || !strings.Contains(evs[0]["reason"].(string), "b/b_test.go") {
		t.Fatalf("task-stacked events = %+v", evs)
	}
	if f, _ := LastFindings(context.Background(), e.p.Store, "g1/a"); len(f) != 0 {
		t.Fatalf("findings recorded for the stacked attempt: %+v", f)
	}
	if !strings.Contains(e.out.String(), "g1/a a1 stack     onto g1/b: ") {
		t.Fatalf("log lacks the stack line:\n%s", e.out)
	}
}

func TestStackOnUnverifiedSiblingWhoseFilesWereChanged(t *testing.T) {
	t.Parallel()
	pass := filepath.Join(t.TempDir(), "pass")
	marker, touch := gateMarker(t)
	e := stackSetup(t, touch+"; "+stackGate(pass, "a", "TestA"), 2, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n", "b/b_test.go": "package b\n", "b/new.go": "package b\n"})},
	},
		goalTask{id: "a", owns: []string{"a.txt", "a/**"}},
		goalTask{id: "b", owns: []string{"b/**"}},
	)
	// The sibling adds b/new.go too, differently: the two changes conflict.
	stackConflictSibling(t, e, "g1/b", map[string]string{"b/new.go": "package b\n\nvar sibling = 1\n"})
	out := e.run(t, "g1/a")
	reason := "stacked on g1/b: waiting for it to be verified"
	if out.Status != store.TaskPending || out.Stacked != "g1/b" || out.Reason != reason {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatal("gate ran after an owns refusal")
	}
	if n := stackCalls(e, runner.RoleImplementer); n != 1 {
		t.Fatalf("implementer ran %d time(s), want 1", n)
	}
	stackAssertTask(t, e, "g1/a", reason, "g1/b")
	evs := stackEvents(t, e, "g1/a")
	if len(evs) != 1 || evs[0]["cause"] != "owns" || evs[0]["sibling"] != "g1/b" || stackList(evs[0]["files"]) != "b/b_test.go,b/new.go" {
		t.Fatalf("task-stacked events = %+v", evs)
	}
	br, err := e.p.Store.GetBranch(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(br.Worktree, "b", "b_test.go"))
	if err != nil || string(b) != stackBase["b/b_test.go"] {
		t.Fatalf("b/b_test.go = %q, %v; want it restored to the start commit", b, err)
	}
	if _, err := os.Stat(filepath.Join(br.Worktree, "b", "new.go")); !os.IsNotExist(err) {
		t.Fatalf("b/new.go still exists (%v); the start commit does not have it", err)
	}
	changed, err := gitx.ChangedFiles(context.Background(), br.Worktree, br.StartSHA)
	if err != nil || strings.Join(changed, ",") != "a.txt" {
		t.Fatalf("committed changes since the start = %v, %v; want only a.txt", changed, err)
	}
	if dirty, err := gitx.HasChanges(context.Background(), br.Worktree); err != nil || dirty {
		t.Fatalf("worktree has uncommitted changes (%v, %v)", dirty, err)
	}
	if f, _ := LastFindings(context.Background(), e.p.Store, "g1/a"); len(f) != 0 {
		t.Fatalf("findings recorded for the stacked attempt: %+v", f)
	}
}

func TestStackNotForTestsOutsideOneSibling(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		pkg   string
		tests []string
		gts   []goalTask
		prep  func(t *testing.T, e *env)
	}{
		{name: "own tests", pkg: "a", tests: []string{"TestA"}, gts: []goalTask{
			{id: "a", owns: []string{"a.txt", "a/**"}}, {id: "b", owns: []string{"b/**"}}}},
		{name: "own and sibling tests", pkg: "a", tests: []string{"TestA"}, gts: []goalTask{
			{id: "a", owns: []string{"a.txt", "a/**"}}, {id: "b", owns: []string{"a/**"}}}},
		{name: "two siblings", pkg: "b", tests: []string{"TestB"}, gts: []goalTask{
			{id: "a", owns: []string{"a.txt"}}, {id: "b", owns: []string{"b/**"}}, {id: "c", owns: []string{"b/b_test.go"}}}},
		{name: "unlocated test", pkg: "b", tests: []string{"TestB", "TestGone"}, gts: []goalTask{
			{id: "a", owns: []string{"a.txt"}}, {id: "b", owns: []string{"b/**"}}}},
		{name: "dropped sibling", pkg: "b", tests: []string{"TestB"}, gts: []goalTask{
			{id: "a", owns: []string{"a.txt"}}, {id: "b", owns: []string{"b/**"}}},
			prep: func(t *testing.T, e *env) { storetest.SetStatus(t, e.p.Store, "g1/b", store.TaskDropped) }},
		{name: "dependent sibling", pkg: "b", tests: []string{"TestB"}, gts: []goalTask{
			{id: "a", owns: []string{"a.txt"}}, {id: "b", owns: []string{"b/**"}, deps: []string{"a"}}}},
		{name: "another goal", pkg: "b", tests: []string{"TestB"}, gts: []goalTask{
			{id: "a", owns: []string{"a.txt"}}},
			prep: func(t *testing.T, e *env) { e.ownsDepsGoal(t, goalTask{id: "b", owns: []string{"b/**"}}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pass := filepath.Join(t.TempDir(), "pass")
			e := stackSetup(t, stackGate(pass, tc.pkg, tc.tests...), 2, runner.Script{
				runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n"}), impl(map[string]string{"a.txt": "again\n"})},
			}, tc.gts...)
			if tc.prep != nil {
				tc.prep(t, e)
			}
			out := e.run(t, "g1/a")
			if out.Status != store.TaskBlocked || out.Stacked != "" || out.Attempts != 2 {
				t.Fatalf("outcome = %+v\n%s", out, e.out)
			}
			if n := stackCalls(e, runner.RoleImplementer); n != 2 {
				t.Fatalf("implementer ran %d time(s), want 2 retries as before", n)
			}
			if evs := stackEvents(t, e, "g1/a"); len(evs) != 0 {
				t.Fatalf("task-stacked events = %+v", evs)
			}
			if f, _ := LastFindings(context.Background(), e.p.Store, "g1/a"); len(f) == 0 {
				t.Fatal("no findings recorded for the failed attempt")
			}
		})
	}
}

// stackVerified marks task id verified, with a branch at the base tip.
func stackVerified(t *testing.T, e *env, id string) {
	t.Helper()
	ctx := context.Background()
	tip, err := gitx.RevParse(ctx, e.root, "main")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.Run(ctx, e.root, "branch", BranchName(id), tip); err != nil {
		t.Fatal(err)
	}
	if err := e.p.Store.SaveBranch(ctx, store.Branch{TaskID: id, Name: BranchName(id), Base: "main", BaseSHA: tip, StartSHA: tip, HeadSHA: tip}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.p.Store, id, store.TaskVerified)
}

func TestStackNextRunChecksGateWithoutImplementer(t *testing.T) {
	t.Parallel()
	pass := filepath.Join(t.TempDir(), "pass")
	e := stackSetup(t, stackGate(pass, "b", "TestB"), 1, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n"})},
		runner.RoleVerifier:    {verdict("pass")},
	},
		goalTask{id: "a", owns: []string{"a.txt"}},
		goalTask{id: "b", owns: []string{"b/**"}},
	)
	stackVerified(t, e, "g1/b")
	if out := e.run(t, "g1/a"); out.Stacked != "g1/b" {
		t.Fatalf("first run = %+v\n%s", out, e.out)
	}
	if err := os.WriteFile(pass, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	out := e.run(t, "g1/a")
	if out.Status != store.TaskVerified || out.Attempts != 0 {
		t.Fatalf("second run = %+v\n%s", out, e.out)
	}
	if n := stackCalls(e, runner.RoleImplementer); n != 1 {
		t.Fatalf("implementer ran %d time(s), want only the first run's", n)
	}
	if n := stackCalls(e, runner.RoleVerifier); n != 1 {
		t.Fatalf("verifier ran %d time(s), want 1", n)
	}
	if !strings.Contains(e.out.String(), "g1/a a2 stack     checking the head") || !strings.Contains(e.out.String(), "g1/a a2 gate      ok") {
		t.Fatalf("log lacks the gate-only attempt:\n%s", e.out)
	}
}

func TestStackGateOnlyAttemptDoesNotUseAnImplementAttempt(t *testing.T) {
	t.Parallel()
	pass := filepath.Join(t.TempDir(), "pass")
	e := stackSetup(t, stackGate(pass, "b", "TestB"), 1, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"a.txt": "a\n"}), impl(map[string]string{"a.txt": "again\n"})},
	},
		goalTask{id: "a", owns: []string{"a.txt"}},
		goalTask{id: "b", owns: []string{"b/**"}},
	)
	stackVerified(t, e, "g1/b")
	if out := e.run(t, "g1/a"); out.Stacked != "g1/b" {
		t.Fatalf("first run = %+v\n%s", out, e.out)
	}
	// g1/b is a dependency now, so its failing tests are g1/a's to fix: no second stacking.
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Stacked != "" || out.Attempts != 1 {
		t.Fatalf("second run = %+v\n%s", out, e.out)
	}
	if n := stackCalls(e, runner.RoleImplementer); n != 2 {
		t.Fatalf("implementer ran %d time(s), want 2: the gate-only attempt leaves max_attempts = 1 for the implementer", n)
	}
	if evs := stackEvents(t, e, "g1/a"); len(evs) != 1 {
		t.Fatalf("task-stacked events = %+v", evs)
	}
}
