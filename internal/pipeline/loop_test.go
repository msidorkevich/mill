package pipeline

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// loopBase is the Go module every loop test repository starts with.
var loopBase = map[string]string{
	"go.mod":                "module example.com/m\n\ngo 1.22\n",
	"internal/x/a.go":       "package x\n",
	"internal/x/a_test.go":  "package x\n\nfunc TestX(t *testing.T) {}\n\nfunc TestY(t *testing.T) {}\n",
	"internal/y/y_test.go":  "package y\n\nfunc TestZ(t *testing.T) {}\n",
	"internal/y/y_other.go": "package y\n",
}

// loopSetup builds an env whose repository holds loopBase, with goal g1 holding task a, which
// owns a.txt. Each run allows maxAttempts implement attempts.
func loopSetup(t *testing.T, check, policy string, maxAttempts int, impls ...runner.Step) *env {
	t.Helper()
	e := setup(t, check, runner.Script{runner.RoleImplementer: impls}, func(c *config.Config) { c.OwnsPolicy = policy; c.MaxAttempts = maxAttempts })
	stackWriteFiles(t, e.root, loopBase)
	if _, err := gitx.CommitAll(context.Background(), e.root, "go module"); err != nil {
		t.Fatal(err)
	}
	e.ownsDepsGoal(t, goalTask{id: "a", owns: []string{"a.txt"}})
	return e
}

// loopEvents returns the data of every event of kind of task id.
func loopEvents(t *testing.T, e *env, id, kind string) []map[string]any {
	t.Helper()
	evs, err := e.p.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != kind {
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

// loopImpls returns n implementer responses, each writing a different a.txt.
func loopImpls(n int) []runner.Step {
	var r []runner.Step
	for i := range n {
		r = append(r, impl(map[string]string{"a.txt": strings.Repeat("a", i+1) + "\n"}))
	}
	return r
}

func TestLoopSameFailingTestsBlockAfterSecondAttempt(t *testing.T) {
	t.Parallel()
	pass := filepath.Join(t.TempDir(), "pass")
	e := loopSetup(t, stackGate(pass, "internal/y", "TestZ"), "warn", 5, loopImpls(5)...)
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if !strings.Contains(out.Reason, "the last two attempts failed the same way (gate failing TestZ)") ||
		!strings.Contains(out.Reason, "`mill task edit g1/a`") {
		t.Fatalf("reason = %q", out.Reason)
	}
	if n := stackCalls(e, runner.RoleImplementer); n != 2 {
		t.Fatalf("implementer ran %d time(s), want 2: attempts 3-5 must not run", n)
	}
	sigs := loopEvents(t, e, "g1/a", SignatureEvent)
	if len(sigs) != 2 || sigs[0]["kind"] != "gate" || stackList(sigs[0]["tests"]) != "TestZ" || stackList(sigs[0]["files"]) != "internal/y/y_test.go" {
		t.Fatalf("signatures = %+v", sigs)
	}
	loops := loopEvents(t, e, "g1/a", LoopEvent)
	if len(loops) != 1 || loops[0]["kind"] != "repeat" || len(loops[0]["signatures"].([]any)) != 2 {
		t.Fatalf("task-loop events = %+v", loops)
	}
}

func TestLoopAlternatingOwnsAndTestsBlock(t *testing.T) {
	t.Parallel()
	pass := filepath.Join(t.TempDir(), "pass")
	e := loopSetup(t, stackGate(pass, "internal/x", "TestX"), "enforce", 5,
		impl(map[string]string{"a.txt": "a\n", "internal/x/a.go": "package x\n\nvar V = 1\n"}),
		// Reverts the refused file, so the gate runs and fails the tests in a_test.go.
		impl(map[string]string{"a.txt": "aa\n", "internal/x/a.go": loopBase["internal/x/a.go"]}),
		impl(map[string]string{"a.txt": "aaa\n"}),
	)
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	want := "attempts alternate between changing internal/x/a.go outside owns and failing its tests; fix the cause instead of retrying: widen owns with `mill task edit g1/a` to include internal/x/a.go, or order the tasks by making g1/a depend on the task that owns them"
	if !strings.Contains(out.Reason, want) {
		t.Fatalf("reason = %q, want it to contain %q", out.Reason, want)
	}
	sigs := loopEvents(t, e, "g1/a", SignatureEvent)
	if len(sigs) != 2 || sigs[0]["kind"] != "owns" || stackList(sigs[0]["files"]) != "internal/x/a.go" ||
		sigs[1]["kind"] != "gate" || stackList(sigs[1]["files"]) != "internal/x/a_test.go" {
		t.Fatalf("signatures = %+v", sigs)
	}
	if loops := loopEvents(t, e, "g1/a", LoopEvent); len(loops) != 1 || loops[0]["kind"] != "alternate" {
		t.Fatalf("task-loop events = %+v", loops)
	}
}

func TestLoopBlocksOnRepeatedOwnsGateAlternation(t *testing.T) {
	t.Parallel()
	change := map[string]string{"a.txt": "a\n", "internal/x/a.go": "package x\n\nvar V = 1\n"}
	revert := map[string]string{"a.txt": "aa\n", "internal/x/a.go": loopBase["internal/x/a.go"]}
	for _, tc := range []struct {
		name   string
		extra  []goalTask
		depend string
	}{
		{name: "no known owner", depend: "depend on the task that owns them"},
		// Two owners, so that mill does not stack the task on either.
		{name: "known owners", depend: "depend on their owner g1/b, g1/c", extra: []goalTask{
			{id: "b", owns: []string{"internal/x/a.go"}}, {id: "c", owns: []string{"internal/x/a.go"}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			// The failing test is in internal/y, unrelated to the refused internal/x/a.go.
			check := stackGate(filepath.Join(t.TempDir(), "pass"), "internal/y", "TestZ")
			e := setup(t, check, runner.Script{runner.RoleImplementer: {impl(change), impl(revert), impl(change), impl(revert)}},
				func(c *config.Config) { c.OwnsPolicy = "enforce"; c.MaxAttempts = 5 })
			stackWriteFiles(t, e.root, loopBase)
			if _, err := gitx.CommitAll(context.Background(), e.root, "go module"); err != nil {
				t.Fatal(err)
			}
			e.ownsDepsGoal(t, append([]goalTask{{id: "a", owns: []string{"a.txt"}}}, tc.extra...)...)
			out := e.run(t, "g1/a")
			if out.Status != store.TaskBlocked || out.Attempts != 3 {
				t.Fatalf("outcome = %+v\n%s", out, e.out)
			}
			for _, want := range []string{
				"attempts alternate between changing internal/x/a.go outside owns and failing TestZ",
				"widen owns with `mill task edit g1/a` to include internal/x/a.go",
				"order the tasks by making g1/a " + tc.depend,
			} {
				if !strings.Contains(out.Reason, want) {
					t.Fatalf("reason = %q, want it to contain %q", out.Reason, want)
				}
			}
			loops := loopEvents(t, e, "g1/a", LoopEvent)
			if len(loops) != 1 || loops[0]["kind"] != "alternate" || len(loops[0]["signatures"].([]any)) != 3 {
				t.Fatalf("task-loop events = %+v", loops)
			}
		})
	}
}

func TestLoopIgnoresSingleAlternationWithUnrelatedTests(t *testing.T) {
	t.Parallel()
	check := stackGate(filepath.Join(t.TempDir(), "pass"), "internal/y", "TestZ")
	e := loopSetup(t, check, "enforce", 2,
		impl(map[string]string{"a.txt": "a\n", "internal/x/a.go": "package x\n\nvar V = 1\n"}),
		impl(map[string]string{"a.txt": "aa\n", "internal/x/a.go": loopBase["internal/x/a.go"]}),
	)
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Attempts != 2 || !strings.Contains(out.Reason, "not verified after 2 attempt(s)") {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	sigs := loopEvents(t, e, "g1/a", SignatureEvent)
	if len(sigs) != 2 || sigs[0]["kind"] != "owns" || sigs[1]["kind"] != "gate" {
		t.Fatalf("signatures = %+v", sigs)
	}
	if loops := loopEvents(t, e, "g1/a", LoopEvent); len(loops) != 0 {
		t.Fatalf("task-loop events = %+v", loops)
	}
}

func TestLoopRetryBlockedSameFailureBlocksAtFirstAttempt(t *testing.T) {
	t.Parallel()
	pass := filepath.Join(t.TempDir(), "pass")
	e := loopSetup(t, stackGate(pass, "internal/y", "TestZ"), "warn", 3, loopImpls(6)...)
	if out := e.run(t, "g1/a"); out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("first run = %+v\n%s", out, e.out)
	}
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Attempts != 1 || !strings.Contains(out.Reason, "failed the same way") {
		t.Fatalf("retry = %+v\n%s", out, e.out)
	}
	if n := stackCalls(e, runner.RoleImplementer); n != 3 {
		t.Fatalf("implementer ran %d time(s), want 3: the retry's first attempt blocks", n)
	}
}

func TestLoopDifferentFailuresKeepRetrying(t *testing.T) {
	t.Parallel()
	// Fails TestX, then TestY, then TestX, ...: never the same twice in a row.
	counter := filepath.Join(t.TempDir(), "n")
	check := `n=$(cat ` + counter + ` 2>/dev/null || echo 0); echo $((n+1)) > ` + counter + `; ` +
		`if [ $((n % 2)) = 0 ]; then t=TestX; else t=TestY; fi; ` +
		`printf -- "--- FAIL: $t (0.00s)\nFAIL\texample.com/m/internal/x\t0.01s\n"; exit 1`
	e := loopSetup(t, check, "warn", 4, loopImpls(4)...)
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Attempts != 4 || !strings.Contains(out.Reason, "not verified after 4 attempt(s)") {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	if n := stackCalls(e, runner.RoleImplementer); n != 4 {
		t.Fatalf("implementer ran %d time(s), want 4", n)
	}
	if sigs := loopEvents(t, e, "g1/a", SignatureEvent); len(sigs) != 4 {
		t.Fatalf("signatures = %+v", sigs)
	}
	if loops := loopEvents(t, e, "g1/a", LoopEvent); len(loops) != 0 {
		t.Fatalf("task-loop events = %+v", loops)
	}
}

func TestLoopTestFileOf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		f, test string
		want    bool
	}{
		{"internal/x/a.go", "internal/x/a_test.go", true},
		{"internal/x/a.go", "internal/x/b_test.go", true},
		{"internal/x/a.go", "internal/y/a_test.go", false},
		{"src/main/java/p/Foo.java", "src/test/java/p/FooTest.java", true},
		{"src/main/java/p/Foo.java", "src/test/java/p/BarTest.java", false},
		{"README.md", "internal/x/a_test.go", false},
	} {
		if got := testFileOf(tc.f, tc.test); got != tc.want {
			t.Errorf("testFileOf(%q, %q) = %v, want %v", tc.f, tc.test, got, tc.want)
		}
	}
}

// loopVaryingGate is a check_cmd that always fails, naming a failing go test that depends on
// the content of file a, so attempts that write different content never fail the same way.
const loopVaryingGate = `printf -- "--- FAIL: TestA$(cat a 2>/dev/null) (0.00s)\nFAIL\texample.com/m\t0.01s\n"; exit 1`
