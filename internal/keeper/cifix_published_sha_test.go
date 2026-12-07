package keeper

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// republishedEvents returns the data of the ci-republished events of g1/a.
func republishedEvents(t *testing.T, e *ciFixEnv) []map[string]any {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	var out []map[string]any
	for _, ev := range evs {
		if ev.Kind != CIRepublishedEvent {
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

// publishOtherTree replaces the published commit of g1/a, on the remote and in its branch row,
// with a commit on the same parent whose tree lacks the task's change: a commit built on a
// parent that lacked something. It returns that commit.
func publishOtherTree(t *testing.T, e *ciFixEnv) string {
	t.Helper()
	ctx := context.Background()
	br, err := e.o.Store.GetBranch(ctx, taskID)
	if err != nil {
		t.Fatal(err)
	}
	parent := git(t, e.root, "rev-parse", br.PublishedSHA+"^")
	sha := git(t, e.root, "commit-tree", e.base+"^{tree}", "-p", parent, "-m", "published on a parent that lacked something")
	git(t, e.root, "push", "-q", "-f", "origin", sha+":refs/heads/"+publish.ReviewRef(taskID))
	br.PublishedSHA = sha
	if err := e.o.Store.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}
	return sha
}

func TestCIFailureOnPublishedTreeThatDiffersRepublishesWithoutFixer(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	old := publishOtherTree(t, e)

	res := e.pass(t)
	if len(e.fake.Calls()) != 0 || len(res.Fixed) != 0 || len(res.Blocked) != 0 || len(res.Rebased) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want no fixer\n%s", len(e.fake.Calls()), res, e.out)
	}
	if len(res.Republished) != 1 {
		t.Fatalf("result = %+v; want re-published\n%s", res, e.out)
	}
	if want := taskID + ": CI failed at " + short(old) + ", but its tree differs"; !strings.Contains(e.out.String(), want) {
		t.Fatalf("output lacks %q:\n%s", want, e.out)
	}
	rec := staleBaseLatest(t, e)
	if evs := republishedEvents(t, e); len(evs) != 1 || evs[0]["sha"] != old || evs[0]["seq"] != float64(rec.Seq) {
		t.Fatalf("ci-republished events = %v; want seq %d sha %s", evs, rec.Seq, old)
	}
	br, err := e.o.Store.GetBranch(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == old || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, branch %+v; want a new published commit", remote, br)
	}
	if got := git(t, e.root, "show", remote+":shared.txt"); got != strings.TrimSuffix(taskSide, "\n") {
		t.Fatalf("re-published shared.txt = %q, want the task's change", got)
	}
	if tk := ciFixStatus(t, e); tk.Status != store.TaskPublished {
		t.Fatalf("status = %s (%s), want published", tk.Status, tk.Reason)
	}

	// The next pass queries CI at the new head and runs no fixer.
	e.ciFixScript(t, "success")
	res = e.pass(t)
	if q := e.ciFixQueried(t); len(q) != 2 || q[0] != old || q[1] != br.PublishedSHA {
		t.Fatalf("status hook queried %v, want %s then %s", q, old, br.PublishedSHA)
	}
	if len(e.fake.Calls()) != 0 || len(res.Republished) != 0 || len(republishedEvents(t, e)) != 1 {
		t.Fatalf("second pass: agent calls %d, result %+v", len(e.fake.Calls()), res)
	}
}

func TestCIFailureOnMatchingPublishedTreeRunsFixerNamingTestedCommit(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "grep -q 'b task' shared.txt", runner.Script{
		runner.RoleImplementer: {implStep(map[string]string{"shared.txt": taskSide + "fixed\n"})},
		runner.RoleVerifier:    {verdictStep("pass")},
	}, true)
	e.ciFixScript(t, "failure", ciFixChecks...)
	pub := e.ciFixPublished(t)

	res := e.pass(t)
	if len(res.Fixed) != 1 || len(res.Republished) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	ip := e.ciFixImplPrompts()
	if len(ip) != 1 {
		t.Fatalf("implementer prompts = %d, want 1\n%s", len(ip), e.out)
	}
	for _, want := range []string{"CI tested the published commit " + pub, "differs from it only by the parent", "FAIL TestHello", "timeout in login"} {
		if !strings.Contains(ip[0], want) {
			t.Fatalf("fixer prompt lacks %q:\n%s", want, ip[0])
		}
	}
	if evs := republishedEvents(t, e); len(evs) != 0 {
		t.Fatalf("ci-republished events = %v, want none", evs)
	}
}

func TestCIFailureOfNoLongerPublishedSHAIsIgnored(t *testing.T) {
	t.Parallel()
	e := ciFixSetup(t, "true", runner.Script{}, false)
	e.ciFixScript(t, "failure", ciFixChecks...)
	old := e.ciFixPublished(t)
	if res := e.pass(t); len(res.CI) != 1 || res.CI[0].SHA != old {
		t.Fatalf("CI changes = %+v\n%s", res.CI, e.out)
	}

	// The published commit changes (a tree that differs, so the fixer would re-publish if it
	// acted on the record); the hook then fails, so the latest record stays the old failure.
	now := publishOtherTree(t, e)
	e.ciFixScript(t, "failure", ciFixChecks...)
	e.o.Cfg.Status = "exit 4"
	e.o.Cfg.CIFix = true
	res := e.pass(t)
	if rec := staleBaseLatest(t, e); rec.SHA != old {
		t.Fatalf("latest CI record = %+v, want the failure of %s", rec, old)
	}
	if len(e.fake.Calls()) != 0 || len(res.Fixed) != 0 || len(res.Republished) != 0 || len(res.Blocked) != 0 {
		t.Fatalf("agent calls = %d, result = %+v; want the stale failure ignored\n%s", len(e.fake.Calls()), res, e.out)
	}
	if n := len(republishedEvents(t, e)); n != 0 || e.ciFixPublished(t) != now {
		t.Fatalf("ci-republished events = %d, published %s; want none and %s", n, e.ciFixPublished(t), now)
	}
}
