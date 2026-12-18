package keeper

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/store"
)

// smoStatusHook installs a status hook that appends the document of every stale event to the
// returned file and exits 3 while the returned fail file exists. Other queries get a pending
// review.
func smoStatusHook(t *testing.T, e *env) (records, fail string) {
	t.Helper()
	dir := t.TempDir()
	records, fail = filepath.Join(dir, "stale-docs"), filepath.Join(dir, "fail")
	status, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "pending", URL: "https://example.test/pr/1", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	statusFile := filepath.Join(dir, "status.json")
	if err := os.WriteFile(statusFile, append(status, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.HookTimeout = config.Duration{Duration: commandTimeout}
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"stale"'*) printf '%s\n' "$in" >> '` + records + `'; ` +
		`if [ -f '` + fail + `' ]; then echo "forge refused"; exit 3; fi; exit 0;; ` +
		`*'"pr-state"'*) echo '{"schema":"mill/pr-state@1","state":"open","number":1,"target":"main","url":"https://example.test/pr/1"}';; ` +
		`*'"pr-comments"'*) exit 64;; *) cat '` + statusFile + `';; esac`
	e.o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	e.o.Pipeline.Cfg = e.o.Cfg
	return records, fail
}

// smoDocs are the stale documents the hook recorded.
func smoDocs(t *testing.T, records string) []hook.Document {
	t.Helper()
	b, err := os.ReadFile(records)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	var docs []hook.Document
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var d hook.Document
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatalf("stale document %q: %v", line, err)
		}
		docs = append(docs, d)
	}
	return docs
}

func smoIDs(docs []hook.Document) []string {
	ids := []string{}
	for _, d := range docs {
		ids = append(ids, d.TaskID)
	}
	return ids
}

func TestStaleMergeOrderSentForChildLeftUnrepublishedAfterParentLands(t *testing.T) {
	t.Parallel()
	e := lmcSetup(t, "local")
	e.o.QueueWork = true // the children are moved but not re-published in the pass
	records, _ := smoStatusHook(t, e.env)
	before := map[string]store.Branch{}
	for _, id := range []string{"g1/c", "g1/gc"} {
		before[id] = lmcBranch(t, e.o.Store, id)
	}
	res := e.pass(t)
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status != store.TaskLanded {
		t.Fatalf("%s is %s, want landed\n%s", taskID, tk.Status, e.out)
	}
	docs := smoDocs(t, records)
	// Only the child of the landed task is stale; its own child still sits on a parent that
	// has not landed.
	if len(docs) != 1 || docs[0].TaskID != "g1/c" {
		t.Fatalf("stale events for %v, want only g1/c\n%s", smoIDs(docs), e.out)
	}
	for _, d := range docs {
		if d.Event != hook.EventStale || d.HeadSHA != before[d.TaskID].PublishedSHA {
			t.Errorf("document %+v, want a stale event at the published head %s", d, before[d.TaskID].PublishedSHA)
		}
	}
	if len(res.StaleHooks) != 1 || !res.StaleHooks[0].OK {
		t.Errorf("StaleHooks = %+v, want one sent", res.StaleHooks)
	}
	// Once sent, the next pass does not send it again.
	e.pass(t)
	if n := len(smoDocs(t, records)); n != 1 {
		t.Errorf("%d stale events after a second pass, want 1", n)
	}
}

func TestStaleMergeOrderNotSentForChildRepublishedInThePass(t *testing.T) {
	t.Parallel()
	e := lmcSetup(t, "ci")
	records, _ := smoStatusHook(t, e.env)
	before := lmcBranch(t, e.o.Store, "g1/c")
	res := e.pass(t)
	if br := lmcBranch(t, e.o.Store, "g1/c"); br.PublishedSHA == before.PublishedSHA || br.Base != "main" {
		t.Fatalf("g1/c branch = %+v, want re-published onto main\n%s", br, e.out)
	}
	if docs := smoDocs(t, records); len(docs) != 0 {
		t.Errorf("stale events for %v, want none\n%s", smoIDs(docs), e.out)
	}
	if len(res.StaleHooks) != 0 {
		t.Errorf("StaleHooks = %+v, want none", res.StaleHooks)
	}
}

func TestStaleMergeOrderFailingHookIsReportedAndSentAgainNextPass(t *testing.T) {
	t.Parallel()
	e := lmcSetup(t, "local")
	e.o.QueueWork = true
	records, fail := smoStatusHook(t, e.env)
	if err := os.WriteFile(fail, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	res := e.pass(t)
	if len(res.StaleHooks) != 1 {
		t.Fatalf("StaleHooks = %+v, want one\n%s", res.StaleHooks, e.out)
	}
	for _, sh := range res.StaleHooks {
		if sh.OK || !strings.Contains(sh.Reason, "forge refused") {
			t.Errorf("stale hook %+v, want a failure naming the hook's output", sh)
		}
	}
	for _, want := range []string{"g1/c: the stale merge-order status was not set", "forge refused", "sent again in the next pass"} {
		if !strings.Contains(e.out.String(), want) {
			t.Errorf("pass output lacks %q:\n%s", want, e.out)
		}
	}
	if n := len(smoDocs(t, records)); n != 1 {
		t.Fatalf("%d stale events in the first pass, want 1", n)
	}
	// It fails again: sent again, still reported.
	if res := e.pass(t); len(res.StaleHooks) != 1 || res.StaleHooks[0].OK {
		t.Fatalf("second pass StaleHooks = %+v, want one failure", res.StaleHooks)
	}
	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	res = e.pass(t)
	if len(res.StaleHooks) != 1 || !res.StaleHooks[0].OK {
		t.Fatalf("third pass StaleHooks = %+v, want one sent\n%s", res.StaleHooks, e.out)
	}
	if n := len(smoDocs(t, records)); n != 3 {
		t.Errorf("%d stale events in three passes, want 3", n)
	}
	if res := e.pass(t); len(res.StaleHooks) != 0 {
		t.Errorf("fourth pass StaleHooks = %+v, want none once sent", res.StaleHooks)
	}
}

func TestStaleMergeOrderNotSentForChildrenOfATaskThatDidNotLand(t *testing.T) {
	t.Parallel()
	e := ksmSetup(t)
	records, _ := smoStatusHook(t, e.env)
	e.ksmPublish(t, taskID)
	e.ksmPublish(t, ksmChild)
	res := e.pass(t)
	if tk := mergeRecheckStatus(t, e.o.Store, taskID); tk.Status == store.TaskLanded {
		t.Fatalf("%s landed, the test needs it open\n%s", taskID, e.out)
	}
	if docs := smoDocs(t, records); len(docs) != 0 || len(res.StaleHooks) != 0 {
		t.Errorf("stale events for %v (%+v), want none\n%s", smoIDs(docs), res.StaleHooks, e.out)
	}
}
