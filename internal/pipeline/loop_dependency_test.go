package pipeline

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

const loopDepFile = "internal/hook/document.go"

// loopDepRun runs g1/a, whose two attempts fail the gate the same way while a request names
// loopDepFile, in a goal of a and siblings, each with the status given for it. It returns the
// task-loop event and the block reason.
func loopDepRun(t *testing.T, siblings []goalTask, statuses map[string]string) (map[string]any, string) {
	t.Helper()
	pass := filepath.Join(t.TempDir(), "pass")
	e := setup(t, stackGate(pass, "internal/y", "TestZ"), runner.Script{runner.RoleImplementer: loopImpls(5)},
		func(c *config.Config) { c.OwnsPolicy = "warn"; c.MaxAttempts = 5 })
	stackWriteFiles(t, e.root, loopBase)
	if _, err := gitx.CommitAll(context.Background(), e.root, "go module"); err != nil {
		t.Fatal(err)
	}
	e.ownsDepsGoal(t, append([]goalTask{{id: "a", owns: []string{"a.txt"}}}, siblings...)...)
	for id, status := range statuses {
		storetest.SetStatus(t, e.p.Store, "g1/"+id, status)
	}
	req := prompt.Finding{Source: "operator", File: loopDepFile, Issue: "also update " + loopDepFile}
	if _, err := e.p.Store.AppendEvent(context.Background(), "attempt-findings", "", "g1/a", map[string]any{"attempt": 0, "findings": []prompt.Finding{req}}); err != nil {
		t.Fatal(err)
	}
	out := e.run(t, "g1/a")
	if out.Status != store.TaskBlocked || out.Attempts != 2 {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	loops := loopEvents(t, e, "g1/a", LoopEvent)
	if len(loops) != 1 {
		t.Fatalf("task-loop events = %+v", loops)
	}
	return loops[0], out.Reason
}

func loopDepOwners(t *testing.T, ev map[string]any) []string {
	t.Helper()
	m, _ := ev["owners"].(map[string]any)
	list, _ := m[loopDepFile].([]any)
	var out []string
	for _, v := range list {
		out = append(out, v.(string))
	}
	return out
}

func TestLoopDependencyNamesPublishedOwnerOfRequestedFile(t *testing.T) {
	t.Parallel()
	ev, reason := loopDepRun(t, []goalTask{{id: "b", owns: []string{loopDepFile}}}, map[string]string{"b": store.TaskPublished})
	if ev["dependency"] != "g1/b" {
		t.Fatalf("dependency = %v, want g1/b; event %+v", ev["dependency"], ev)
	}
	if got := loopDepOwners(t, ev); strings.Join(got, ",") != "g1/b" {
		t.Fatalf("owners = %v", got)
	}
	want := "the last two attempts failed the same way (gate failing TestZ); fix the cause instead of retrying: widen owns with `mill task edit g1/a` to include the files the fix needs, or order the tasks by making g1/a depend on the task that owns them"
	if reason != want {
		t.Fatalf("reason = %q, want %q", reason, want)
	}
}

func TestLoopDependencyEmptyForPendingOwnerStillListsIt(t *testing.T) {
	t.Parallel()
	ev, _ := loopDepRun(t, []goalTask{{id: "b", owns: []string{loopDepFile}}}, nil)
	if ev["dependency"] != "" {
		t.Fatalf("dependency = %v, want empty", ev["dependency"])
	}
	if got := loopDepOwners(t, ev); strings.Join(got, ",") != "g1/b" {
		t.Fatalf("owners = %v, want [g1/b]", got)
	}
}

func TestLoopDependencyEmptyWhenOwnerDependsOnTask(t *testing.T) {
	t.Parallel()
	ev, _ := loopDepRun(t, []goalTask{{id: "b", owns: []string{loopDepFile}, deps: []string{"a"}}}, map[string]string{"b": store.TaskVerified})
	if ev["dependency"] != "" {
		t.Fatalf("dependency = %v, want empty for a cycle", ev["dependency"])
	}
}

func TestLoopDependencyEmptyWhenTwoOwnersAreEligible(t *testing.T) {
	t.Parallel()
	ev, _ := loopDepRun(t, []goalTask{
		{id: "b", owns: []string{loopDepFile}},
		{id: "c", owns: []string{"internal/hook/*.go"}},
	}, map[string]string{"b": store.TaskVerified, "c": store.TaskPublished})
	if ev["dependency"] != "" {
		t.Fatalf("dependency = %v, want empty for two owners", ev["dependency"])
	}
	if got := loopDepOwners(t, ev); len(got) != 2 {
		t.Fatalf("owners = %v, want both", got)
	}
}
