package keeper

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// staleBaseEvents returns the data of the ci-stale-base events of g1/a.
func staleBaseEvents(t *testing.T, e *ciFixEnv) []map[string]any {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != CIStaleBaseEvent {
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

// staleBaseLatest is the latest CI record of g1/a.
func staleBaseLatest(t *testing.T, e *ciFixEnv) cistatus.Record {
	t.Helper()
	rec, found, err := cistatus.Latest(context.Background(), e.o.Store, taskID)
	if err != nil || !found {
		t.Fatalf("latest CI record = %+v, %v, %v", rec, found, err)
	}
	return rec
}

func TestCIFailureOnStaleBaseIsRestackedAndRepublishedWithoutFixer(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	old := e.ciFixPublished(t)
	tip := e.moveMain(t, "other.txt", "other\n")

	res := e.pass(t)
	if len(e.fake.Calls()) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want no fixer\n%s", len(e.fake.Calls()), res, e.out)
	}
	if len(res.Rebased) != 1 || res.Rebased[0].OntoSHA != tip || len(res.Republished) != 1 {
		t.Fatalf("result = %+v; want restacked onto %s and republished\n%s", res, tip, e.out)
	}
	want := taskID + ": CI failed at " + short(old) + " on a stale base; restacking onto " + short(tip) + " and waiting for the new CI result"
	if !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	rec := staleBaseLatest(t, e)
	evs := staleBaseEvents(t, e)
	if len(evs) != 1 || evs[0]["sha"] != old || evs[0]["target"] != tip || evs[0]["seq"] != float64(rec.Seq) {
		t.Fatalf("ci-stale-base events = %v; want seq %d sha %s target %s", evs, rec.Seq, old, tip)
	}

	br, err := e.o.Store.GetBranch(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == old || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, branch %+v; want the restacked head published", remote, br)
	}
	if out := git(t, e.root, "merge-base", "--is-ancestor", tip, remote); out != "" {
		t.Fatalf("merge-base output = %q", out)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}

	// The next pass queries CI at the new head.
	e.ciFixScript(t, "success")
	res = e.pass(t)
	if q := e.ciFixQueried(t); len(q) != 2 || q[0] != old || q[1] != br.PublishedSHA {
		t.Fatalf("status hook queried %v, want %s then %s", q, old, br.PublishedSHA)
	}
	if len(e.fake.Calls()) != 0 || len(res.Rebased) != 0 || len(staleBaseEvents(t, e)) != 1 {
		t.Fatalf("second pass: agent calls %d, result %+v", len(e.fake.Calls()), res)
	}
}

func TestCIStaleBaseEventMarksFailureAsActedOn(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, false)
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)
	if res := e.pass(t); len(res.CI) != 1 || res.CI[0].SHA != pub {
		t.Fatalf("CI changes = %+v\n%s", res.CI, e.out)
	}
	// The failure stays the latest record of the published head, on a base behind main; the
	// event records the current tip as the target, so it is acted on for that tip.
	tip := e.moveMain(t, "other.txt", "other\n")
	rec := staleBaseLatest(t, e)
	goalID, _ := store.SplitTaskID(taskID)
	if _, err := e.o.Store.AppendEvent(context.Background(), CIStaleBaseEvent, goalID, taskID,
		map[string]any{"seq": rec.Seq, "sha": rec.SHA, "target": tip}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.script); err != nil {
		t.Fatal(err)
	}
	e.o.Cfg.CIFix = true
	res := e.pass(t)
	if len(e.fake.Calls()) != 0 || len(res.Fixed) != 0 || len(res.Rebased) != 0 || len(res.Republished) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want the failure left alone\n%s", len(e.fake.Calls()), res, e.out)
	}
	if n := len(staleBaseEvents(t, e)); n != 1 || e.ciFixPublished(t) != pub {
		t.Fatalf("ci-stale-base events = %d, published %s; want 1 and %s", n, e.ciFixPublished(t), pub)
	}
}

func TestCIFailureWithoutStaleBaseStillRunsFixer(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)

	res := e.pass(t)
	if len(res.Fixed) != 1 || len(res.Rebased) != 0 || len(res.Republished) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if len(e.ciFixImplPrompts()) != 1 || len(staleBaseEvents(t, e)) != 0 {
		t.Fatalf("implementer runs = %d, ci-stale-base events %v", len(e.ciFixImplPrompts()), staleBaseEvents(t, e))
	}
}
