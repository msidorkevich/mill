package keeper

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// ciTriageDocsOnly re-publishes g1/a as a change that only adds docs/notes.md.
func ciTriageDocsOnly(t *testing.T, e *rerunEnv) {
	t.Helper()
	ctx := context.Background()
	if err := os.WriteFile(filepath.Join(e.wt, "shared.txt"), []byte(original), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, e.wt, "add", "shared.txt")
	if err := os.MkdirAll(filepath.Join(e.wt, "docs"), 0o755); err != nil {
		t.Fatal(err)
	}
	head := writeCommit(t, e.wt, "docs/notes.md", "notes\n", "docs only")
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	br.HeadSHA, br.GateSHA = head, head
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	if _, err := publish.Publish(ctx, publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	if files := strings.Fields(git(t, e.root, "diff", "--name-only", e.ciFixPublished(t)+"^", e.ciFixPublished(t))); strings.Join(files, ",") != "docs/notes.md" {
		t.Fatalf("published change touches %v, want only docs/notes.md", files)
	}
}

// ciTriageReran asserts one rerun with reason and no send-back, fixer or ci-fix-started event.
func ciTriageReran(t *testing.T, e *rerunEnv, reason, logged string) {
	t.Helper()
	evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent)
	if n := e.reruns(t); n != 1 || len(evs) != 1 || evs[0]["reason"] != reason || evs[0]["sha"] != e.ciFixPublished(t) {
		t.Fatalf("reruns = %d, ci-rerun events = %v; want one with reason %s\n%s", n, evs, reason, e.out)
	}
	if q := e.queued(t); q != 0 {
		t.Fatalf("queued fixers = %d, want 0\n%s", q, e.out)
	}
	if evs := cbmEvents(t, e.ciFixEnv, taskID, CIFixStartedEvent); len(evs) != 0 {
		t.Fatalf("ci-fix-started events = %v; want none", evs)
	}
	if tk := ciFixStatus(t, e.ciFixEnv); tk.SentBack || !store.IsPublished(tk.Status) {
		t.Fatalf("task is %s (sent back %v), want still published\n%s", tk.Status, tk.SentBack, e.out)
	}
	if !strings.Contains(e.out.String(), taskID+": "+logged) {
		t.Fatalf("output lacks %q:\n%s", logged, e.out)
	}
}

// ciTriageSentBack asserts no rerun and the failure handed to the fixer queue.
func ciTriageSentBack(t *testing.T, e *rerunEnv) {
	t.Helper()
	if n, q := e.reruns(t), e.queued(t); n != 0 || q != 1 {
		t.Fatalf("reruns = %d, queued fixers = %d; want 0 and 1\n%s", n, q, e.out)
	}
	if evs := cbmEvents(t, e.ciFixEnv, taskID, CIRerunEvent); len(evs) != 0 {
		t.Fatalf("ci-rerun events = %v; want none", evs)
	}
}

func TestCITriageDocsOnlyChangeRerunsRedTest(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	// A docs-only change reaches nothing, without running ci_reach_cmd.
	e.o.Cfg.CIReachCmd = "exit 3"
	ciTriageDocsOnly(t, e)
	e.ciFixScript(t, "failure", failing("TestMine", "example.test/m"))
	e.pass(t)
	ciTriageReran(t, e, store.CIRerunReasonUnreachable, "CI red on TestMine, not reachable from this change: re-running CI")
}

func TestCITriageSendsBackFailureInImporterOfChangedPackage(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.Cfg.CIReachCmd = "echo example.test/m; echo example.test/m/importer"
	e.ciFixScript(t, "failure", failing("TestImporter", "example.test/m/importer"))
	e.pass(t)
	ciTriageSentBack(t, e)
}

func TestCITriageRerunsFailureInUnrelatedPackage(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.Cfg.CIReachCmd = "echo example.test/m; echo example.test/m/importer"
	e.ciFixScript(t, "failure", failing("TestOther", "example.test/m/other"))
	e.pass(t)
	ciTriageReran(t, e, store.CIRerunReasonUnreachable, "CI red on TestOther, not reachable from this change: re-running CI")
}

func TestCITriageRerunsReachableKnownFlakyTest(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	if _, err := e.o.Store.AppendEvent(context.Background(), "ci-flaky", "g1", taskID, store.CIFlakyData{SHA: "0000000", Tests: []string{"TestMine"}}); err != nil {
		t.Fatal(err)
	}
	e.ciFixScript(t, "failure", failing("TestMine", "example.test/m"))
	e.pass(t)
	ciTriageReran(t, e, store.CIRerunReasonKnownFlaky, "CI red on TestMine, known flaky: re-running CI")
}

func TestCITriageSendsBackWhenReachCannotBeComputed(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.Cfg.CIReachCmd = "exit 3"
	e.ciFixScript(t, "failure", failing("TestOther", "example.test/m/other"))
	e.pass(t)
	ciTriageSentBack(t, e)
}

func TestCITriageWithoutReachCmdSendsBackUnknownFlakyTest(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.Cfg.CIReachCmd = ""
	e.ciFixScript(t, "failure", failing("TestOther", "example.test/m/other"))
	e.pass(t)
	ciTriageSentBack(t, e)
}

func TestCITriageRerunsUnreachableFailureInGitHubActionsLog(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.Cfg.CIReachCmd = "echo example.test/m"
	logFile := filepath.Join("..", "cistatus", "testdata", "github-gotestsum.log")
	log, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	e.ciFixScript(t, "failure", hook.StatusCheck{Name: "check", State: "failure", URL: "https://ci.example/check", Summary: "failed", Log: string(log)})
	e.pass(t)
	ciTriageReran(t, e, store.CIRerunReasonUnreachable, "CI red on TestPlannerKillsLeftoverInNewProcessGroupAndSparesUnrelatedOne, not reachable from this change: re-running CI")
	if strings.Contains(e.out.String(), "CI triage cannot decide") {
		t.Fatalf("output says CI triage cannot decide:\n%s", e.out)
	}
}

func TestCITriageDirectPathRerunsUnreachableFailure(t *testing.T) {
	t.Parallel()
	e := rerunSetup(t)
	e.o.QueueWork = false
	e.ciFixScript(t, "failure", failing("TestOther", "example.test/m/other"))
	e.pass(t)
	ciTriageReran(t, e, store.CIRerunReasonUnreachable, "CI red on TestOther, not reachable from this change: re-running CI")
	if p := e.ciFixImplPrompts(); len(p) != 0 {
		t.Fatalf("the implementer ran %d times, want 0", len(p))
	}
}
