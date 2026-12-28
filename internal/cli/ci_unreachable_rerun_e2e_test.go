//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// This test publishes a docs-only task to a bare remote with the fake runner and a fake forge
// (a status hook script). The forge's CI fails on a test of a package the change cannot reach,
// the keeper re-runs CI instead of sending the task back, the re-run passes and the PR merges.
// Time is injected and every wait is a testenv wait.

const ciUnreachTest = "TestUnrelated"

// ciUnreachSetup makes a repo with a Go module of two packages, the goal g1 whose one task g1/a
// changes only docs/x.md, and the fake forge, and runs the task to publication. The status hook
// reports the failing CI of ciUnreachTest until it has been asked to re-run and the test
// creates "release" in the returned forge directory; then it reports success. It returns the
// forge directory.
func ciUnreachSetup(t *testing.T) (root, bare, forgeDir string, s *store.Store) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{cseTask: "docs/x.md"}), "ci_fix = true\n")
	for name, body := range map[string]string{
		"go.mod":         "module example.test/m\n\ngo 1.22\n",
		"mine/mine.go":   "package mine\n\nfunc Mine() int { return 1 }\n",
		"other/other.go": "package other\n\nfunc Other() int { return 2 }\n",
	} {
		p := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	gitC(t, root, "add", "-A")
	gitC(t, root, "commit", "-q", "-m", "go module")
	bare = addRemote(t, root)

	forgeDir = t.TempDir()
	statusJSON := func(state string, checks ...hook.StatusCheck) string {
		b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: state, Checks: append([]hook.StatusCheck{}, checks...)})
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	failing := hook.StatusCheck{Name: "unit", State: "failure", Summary: "FAIL " + ciUnreachTest,
		Log: "--- FAIL: " + ciUnreachTest + " (0.00s)\nFAIL\nFAIL\texample.test/m/other\t0.01s\n"}
	for name, body := range map[string]string{"failure.json": statusJSON("failure", failing), "success.json": statusJSON("success")} {
		if err := os.WriteFile(filepath.Join(forgeDir, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := `in=$(cat); doc=$(printf '%s' "$in" | tr -d '\n')
case "$MILL_HOOK_EVENT" in
rerun) : > ` + testenv.Quote(filepath.Join(forgeDir, "rerun")) + `; exit 0;;
pr-state) br=$(printf '%s' "$doc" | sed -n 's/.*"branch":"\([^"]*\)".*/\1/p'); st=open
  git -C ` + testenv.Quote(bare) + ` merge-base --is-ancestor "refs/heads/$br" refs/heads/main 2>/dev/null && st=merged
  printf '{"schema":"mill/pr-state@1","number":1,"state":"%s","target":"main","url":""}\n' "$st"; exit 0;;
pr-list) echo '{"schema":"mill/pr-list@1","prs":[]}'; exit 0;;
status) ;;
*) exit 0;;
esac
if [ -f ` + testenv.Quote(filepath.Join(forgeDir, "rerun")) + ` ] && [ -f ` + testenv.Quote(filepath.Join(forgeDir, "release")) + ` ]; then
  cat ` + testenv.Quote(filepath.Join(forgeDir, "success.json")) + `
else
  cat ` + testenv.Quote(filepath.Join(forgeDir, "failure.json")) + `
fi
`
	statusSh := filepath.Join(forgeDir, "status.sh")
	testenv.WriteExecutable(t, statusSh, []byte(script))

	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), `publish = "manual"`, `publish = "auto"`, 1)
	top := "status = \"sh " + statusSh + "\"\nstatus_interval = \"1ms\"\nhook_timeout = \"" + runwHookTimeout + "\"\n"
	if err := os.WriteFile(cfgPath, []byte(top+cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "Docs", schedTask{id: "a", file: "docs/x.md"}))
	cseRun(t, root, "run", "g1")
	s = openTestStore(t, root)
	if st, _ := statusOf(t, s, cseTask); st != store.TaskPublished {
		t.Fatalf("%s = %s, want published", cseTask, st)
	}
	return root, bare, forgeDir, s
}

// ciUnreachEvents returns the data of the events of kind of g1/a.
func ciUnreachEvents(t *testing.T, s *store.Store, kind string) []map[string]any {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), cseTask)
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

func TestCIUnreachableRedTestRerunsCIAndDocsOnlyTaskLands(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, forgeDir, s := ciUnreachSetup(t)
	ctx := context.Background()
	attempts, err := s.MaxAttemptN(ctx, cseTask)
	if err != nil {
		t.Fatal(err)
	}
	published := ciPollPublishedSHA(t, s, cseTask)

	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "keep", "--watch")

	// The failing test is in a package the docs-only change cannot reach: CI is re-run.
	var reruns []map[string]any
	waitSched(t, r, "the keeper to re-run the unreachable CI failure", func() bool {
		reruns = ciUnreachEvents(t, s, "ci-rerun")
		return len(reruns) > 0
	})
	if len(reruns) != 1 || reruns[0]["reason"] != store.CIRerunReasonUnreachable || reruns[0]["sha"] != published {
		t.Fatalf("ci-rerun events = %v, want one with reason %s at %s", reruns, store.CIRerunReasonUnreachable, published)
	}

	// While CI re-runs, needs says why, and the task is neither sent back nor re-attempted.
	var needs string
	runwEventuallyUntil(t, "mill needs to say CI is re-running", runwOutput(r.stdout, r.stderr), testenv.End{What: "mill keep --watch returned", C: r.exited}, func() bool {
		needs = cseRun(t, root, "needs").stdout
		return strings.Contains(needs, "not reachable from this change: re-running CI")
	})
	if err := os.WriteFile(filepath.Join(forgeDir, "release"), nil, 0o644); err != nil {
		t.Fatal(err)
	}

	// CI passes on the re-run: the test is recorded as flaky.
	var flaky []map[string]any
	waitSched(t, r, "the keeper to record the flaky test", func() bool {
		flaky = ciUnreachEvents(t, s, "ci-flaky")
		return len(flaky) > 0
	})
	if len(flaky) != 1 || flaky[0]["sha"] != published || !strings.Contains(strings.Join(ciUnreachStrings(flaky[0]["tests"]), " "), ciUnreachTest) {
		t.Fatalf("ci-flaky events = %v, want one naming %s at %s", flaky, ciUnreachTest, published)
	}

	if n := len(ciUnreachEvents(t, s, keeper.CIFixStartedEvent)); n != 0 {
		t.Errorf("%s has %d %s events, want none", cseTask, n, keeper.CIFixStartedEvent)
	}
	if got, err := s.MaxAttemptN(ctx, cseTask); err != nil || got != attempts {
		t.Errorf("attempts of %s = %d (%v), want unchanged %d", cseTask, got, err, attempts)
	}
	tk, err := s.GetTask(ctx, cseTask)
	if err != nil || !tk.Approved || tk.SentBack || !store.IsPublished(tk.Status) {
		t.Errorf("%s = %+v (%v), want still approved, published and not sent back", cseTask, tk, err)
	}
	if got := ciPollPublishedSHA(t, s, cseTask); got != published {
		t.Errorf("published head = %s, want unchanged %s", got, published)
	}

	// The forge reports the PR merged: the task lands.
	mergeReview(t, forge(t, bare), cseTask)
	waitStatus(t, s, r, cseTask, store.TaskLanded)
}

// ciUnreachStrings converts a decoded JSON array of strings.
func ciUnreachStrings(v any) []string {
	var out []string
	items, _ := v.([]any)
	for _, it := range items {
		if s, ok := it.(string); ok {
			out = append(out, s)
		}
	}
	return out
}
