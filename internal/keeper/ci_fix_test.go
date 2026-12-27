package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

const ciFixInterval = 2 * time.Minute

// ciFixEnv is a keeper env whose task g1/a is published, with a scripted status hook and an
// injected clock.
type ciFixEnv struct {
	*env
	script string // the JSON the status hook prints; missing makes the hook fail
	calls  string // one line per status hook run: the head_sha it was asked about
	now    time.Time
}

// ciFixSetup publishes g1/a and configures a status hook that logs the head it is asked about
// and prints the scripted document. ciFix sets ci_fix.
func ciFixSetup(t *testing.T, checkCmd string, script runner.Script, ciFix bool) *ciFixEnv {
	t.Helper()
	e := &ciFixEnv{env: setup(t, checkCmd, script), now: time.Unix(0, 0)}
	dir := t.TempDir()
	e.script, e.calls = filepath.Join(dir, "status.json"), filepath.Join(dir, "calls")
	if _, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID}); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.OnUpdate = "echo https://example.test/pr/1"
	// A ready event (the PR leaves draft) is not a query: it is answered and not logged. Nor is
	// the base watch's base-status event: it reports the base green and is not logged.
	e.o.Cfg.Status = `in=$(cat); case "$in" in *'"event":"ready"'*) exit 0;; *'"event":"base-status"'*) echo '{"schema":"mill/status@1","state":"success","checks":[]}'; exit 0;; esac; ` +
		`{ printf '%s' "$in" | sed -n 's/.*"head_sha":"\([^"]*\)".*/\1/p'; echo; } >> '` + e.calls + `'; cat '` + e.script + `' || exit 4`
	e.o.Cfg.StatusInterval = config.Duration{Duration: ciFixInterval}
	e.o.Cfg.CIFix = ciFix
	e.o.Now = func() time.Time { return e.now }
	return e
}

// ciFixScript makes the status hook report state with checks.
func (e *ciFixEnv) ciFixScript(t *testing.T, state string, checks ...hook.StatusCheck) {
	t.Helper()
	if checks == nil {
		checks = []hook.StatusCheck{}
	}
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: state, URL: "https://example.test/pr/1", Checks: checks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(e.script, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// ciFixQueried lists the heads the status hook was asked about.
func (e *ciFixEnv) ciFixQueried(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(e.calls)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return strings.Fields(string(b))
}

// ciFixPublished is the published head of g1/a.
func (e *ciFixEnv) ciFixPublished(t *testing.T) string {
	t.Helper()
	br, err := e.o.Store.GetBranch(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return br.PublishedSHA
}

// ciFixImplPrompts are the implementer prompts the fake runner got.
func (e *ciFixEnv) ciFixImplPrompts() []string {
	var out []string
	for _, c := range e.fake.Calls() {
		if c.Role == runner.RoleImplementer {
			out = append(out, c.Prompt)
		}
	}
	return out
}

func ciFixStatus(t *testing.T, e *ciFixEnv) store.Task {
	t.Helper()
	tk, err := e.o.Store.GetTask(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	return tk
}

var ciFixChecks = []hook.StatusCheck{
	{Name: "lint", State: "success", URL: "https://ci.example/lint", Summary: "clean"},
	{Name: "unit", State: "failure", URL: "https://ci.example/unit", Summary: "FAIL TestHello"},
	{Name: "e2e", State: "failure", URL: "https://ci.example/e2e", Summary: "timeout in login"},
}

func TestCIFixDisabledRecordsFailureWithoutFixer(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, false)
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)

	res := e.pass(t)
	if len(res.CI) != 1 || res.CI[0].State != "failure" || res.CI[0].SHA != pub {
		t.Fatalf("CI changes = %+v\n%s", res.CI, e.out)
	}
	if !strings.Contains(e.out.String(), taskID+": CI failure at "+short(pub)+": unit, e2e") {
		t.Fatalf("output does not show the failure:\n%s", e.out)
	}
	if n := len(e.fake.Calls()); n != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 || len(res.Republished) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want no fixer", n, res)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskCIRed {
		t.Fatalf("status = %s (%s), want ci-red", tk.Status, tk.Reason)
	}
}

func TestCIFixIgnoresFailureOfOlderHead(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, false)
	e.ciFixScript(t, "failure", ciFixChecks...)
	old := e.ciFixPublished(t)
	if res := e.pass(t); len(res.CI) != 1 || res.CI[0].SHA != old {
		t.Fatalf("CI changes = %+v\n%s", res.CI, e.out)
	}

	// The task is restacked and re-published; the hook then fails, so the latest record stays
	// the failure of the old head.
	e.recordResolution(t, e.moveMain(t, "shared.txt", mainSide))
	if err := os.Remove(e.script); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.CIFix = true
	res := e.pass(t)
	if len(res.Republished) != 1 || e.ciFixPublished(t) == old {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if n := len(e.fake.Calls()); n != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want the old head's failure ignored", n, res)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}
}

func TestCIFixSameFailureIsNotSentBackTwice(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	pub := rsbPass(t, e)

	// Put back as published at the same head: the same failure record is not acted on again,
	// even when the hook is queried again and reports it unchanged.
	storetest.SetStatus(t, e.o.Store, taskID, store.TaskPublished)
	e.now = e.now.Add(ciFixInterval)
	res := e.pass(t)
	// The first pass read the failure again before it sent the task back.
	if q := e.ciFixQueried(t); len(q) != 3 || q[2] != pub {
		t.Fatalf("status hook queried %v, want %s three times", q, pub)
	}
	if n := len(e.ciFixImplPrompts()); n != 0 || len(res.Blocked) != 0 || len(res.CI) != 0 || len(fixNothingEvents(t, e, CIFixStartedEvent)) != 1 {
		t.Fatalf("implementer runs = %d, result = %+v; want the failure not acted on twice", n, res)
	}
	// The status follows the recorded failure again.
	if tk := ciFixStatus(t, e); tk.Status != store.TaskCIRed {
		t.Fatalf("status = %s (%s), want ci-red", tk.Status, tk.Reason)
	}
}
