package keeper

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// rerunEnv is a ciFixEnv whose status hook records the rerun events it gets.
type rerunEnv struct {
	*ciFixEnv
	sent string // one line per rerun event the hook got
	fail string // the hook fails the rerun event while this file exists
}

// rerunSetup is a CI-fix env with a module in its repository, whose status hook logs reruns.
func rerunSetup(t *testing.T) *rerunEnv {
	t.Helper()
	e := &rerunEnv{ciFixEnv: ciFixSetup(t, "true", runner.Script{}, true)}
	dir := t.TempDir()
	e.sent, e.fail = filepath.Join(dir, "sent"), filepath.Join(dir, "fail")
	git(t, e.root, "rev-parse", "--git-dir")
	if err := os.WriteFile(filepath.Join(e.root, ".git", "info", "exclude"), []byte("go.mod\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(e.root, "go.mod"), []byte("module example.test/m\n\ngo 1.22\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	inner := e.o.Cfg.Status
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"rerun"'*) [ -e '` + e.fail + `' ] && exit 5; echo rerun >> '` + e.sent + `'; exit 0;; esac; printf '%s' "$in" | ` + inner
	e.o.QueueWork = true
	// The change reaches the module's root package only.
	e.o.Cfg.CIReachCmd = "echo example.test/m"
	return e
}

func (e *rerunEnv) reruns(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(e.sent)
	if os.IsNotExist(err) {
		return 0
	}
	if err != nil {
		t.Fatal(err)
	}
	return len(strings.Fields(string(b)))
}

// failing is a failed check whose log names the failing test of the package pkg.
func failing(test, pkg string) hook.StatusCheck {
	return hook.StatusCheck{Name: "unit", State: "failure", URL: "https://ci.example/unit", Summary: "failed",
		Log: "--- FAIL: " + test + " (0.00s)\nFAIL\nFAIL\t" + pkg + "\t0.01s\n"}
}

func (e *rerunEnv) queued(t *testing.T) int {
	t.Helper()
	q, err := e.o.Store.KeeperWorkQueue(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(q)
}

func TestCIRerunAfterFixNothingSendsOnceAndRecordsEvent(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.QueueWork = false
	e.o.Cfg.CIFix = false
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	e.pass(t) // records the failure
	rec := staleBaseLatest(t, e.ciFixEnv)
	if _, err := e.o.Store.AppendEvent(context.Background(), CIFixNothingEvent, "g1", taskID, map[string]any{"seq": rec.Seq, "sha": pub}); err != nil {
		t.Fatal(err)
	}
	e.pass(t)
	e.pass(t)
	if n := e.reruns(t); n != 1 {
		t.Fatalf("reruns sent = %d, want 1\n%s", n, e.out)
	}
	evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent)
	if len(evs) != 1 || evs[0]["sha"] != pub || evs[0]["seq"] != float64(rec.Seq) || evs[0]["reason"] != store.CIRerunReasonFixNothing {
		t.Fatalf("ci-rerun events = %v; want one for %s with reason %s", evs, pub, store.CIRerunReasonFixNothing)
	}
	if want := taskID + ": CI failed at " + short(pub) + " in unit, e2e; re-running the failed jobs once"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
}

func TestCIRerunOfFailureInUnchangedPackageQueuesNoFixer(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "failure", failing("TestFlaky", "example.test/m/other"))
	pub := e.ciFixPublished(t)
	e.pass(t)
	if n, q := e.reruns(t), e.queued(t); n != 1 || q != 0 {
		t.Fatalf("reruns = %d, queued fixers = %d; want 1 and 0\n%s", n, q, e.out)
	}
	evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent)
	if len(evs) != 1 || evs[0]["sha"] != pub || strings.Join(strs(evs[0]["failed"]), ",") != "TestFlaky" {
		t.Fatalf("ci-rerun events = %v; want one for TestFlaky at %s", evs, pub)
	}
	if evs[0]["reason"] != store.CIRerunReasonUnreachable {
		t.Fatalf("ci-rerun reason = %v, want %s", evs[0]["reason"], store.CIRerunReasonUnreachable)
	}
	if want := taskID + ": CI red on TestFlaky, not reachable from this change: re-running CI"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}

	// A second pass at the same head sends no second rerun; the failure goes to the fixer.
	e.pass(t)
	if n, q := e.reruns(t), e.queued(t); n != 1 || q != 1 {
		t.Fatalf("after the second pass reruns = %d, queued fixers = %d; want 1 and 1\n%s", n, q, e.out)
	}
	if evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent); len(evs) != 1 {
		t.Fatalf("ci-rerun events = %v; want one", evs)
	}
}

func strs(v any) []string {
	var out []string
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func TestCIRerunSkippedForFailureInChangedPackage(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "failure", failing("TestMine", "example.test/m"))
	e.pass(t)
	if n, q := e.reruns(t), e.queued(t); n != 0 || q != 1 {
		t.Fatalf("reruns = %d, queued fixers = %d; want 0 and 1\n%s", n, q, e.out)
	}
	if evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent); len(evs) != 0 {
		t.Fatalf("ci-rerun events = %v; want none", evs)
	}
}

func TestCIRerunSkippedWhenFailingTestsCannotBeNamed(t *testing.T) {
	t.Parallel()
	for name, log := range map[string]string{
		"no test":       "exit status 1\n",
		"build failure": "FAIL\texample.test/m/other [build failed]\n",
		"no package":    "--- FAIL: TestX (0.00s)\n",
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := rerunSetup(t)
			e.ciFixScript(t, "failure", hook.StatusCheck{Name: "unit", State: "failure", Log: log})
			e.pass(t)
			if n, q := e.reruns(t), e.queued(t); n != 0 || q != 1 {
				t.Fatalf("reruns = %d, queued fixers = %d; want 0 and 1\n%s", n, q, e.out)
			}
		})
	}
}

func TestCIRerunHookFailureRecordsNoEventAndIsRetried(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.ciFixScript(t, "failure", failing("TestFlaky", "example.test/m/other"))
	if err := os.WriteFile(e.fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	e.pass(t)
	if evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent); len(evs) != 0 || e.reruns(t) != 0 || e.queued(t) != 0 {
		t.Fatalf("ci-rerun events = %v, reruns = %d, queued = %d; want none\n%s", evs, e.reruns(t), e.queued(t), e.out)
	}
	if !strings.Contains(e.out.String(), "was not re-run") {
		t.Fatalf("output does not report the failed hook:\n%s", e.out)
	}
	if err := os.Remove(e.fail); err != nil {
		t.Fatal(err)
	}
	e.pass(t)
	if evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent); len(evs) != 1 || e.reruns(t) != 1 {
		t.Fatalf("ci-rerun events = %v, reruns = %d; want one each\n%s", evs, e.reruns(t), e.out)
	}
}
