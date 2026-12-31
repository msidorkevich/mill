package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

const independentPlan = `{
  "goal": "Indep",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write b.txt", "acceptance": ["b.txt exists"],
     "checks": ["test -f b.txt"], "owns": ["b.txt"], "depends_on": [], "size": "S"}
  ]
}`

// keepRepo is a repo with a bare remote and goal g1 whose independent tasks a and b are
// verified; checkCmd is the gate.
func keepRepo(t *testing.T, checkCmd string) string {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	// keep tests approve tasks themselves; publish = auto has its own tests.
	raw = bytes.Replace(raw, []byte(`check_cmd = "true"`), []byte("check_cmd = '"+checkCmd+"'"), 1)
	if err := os.WriteFile(cfgPath, raw, 0o644); err != nil {
		t.Fatal(err)
	}
	tuiManualPublish(t, root)
	// goalRepo already created g1 (fan-in plan); a second goal holds the independent tasks.
	if r := run(t, root, nil, "plan", "--file", writePlan(t, independentPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	if r := run(t, root, nil, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	addRemote(t, root)
	return root
}

func TestKeepPrintsSummaryAndNothingToDo(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	addRemote(t, root)
	r := run(t, root, nil, "keep")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Nothing to do.") {
		t.Fatalf("keep: %+v", r)
	}
}

func TestKeepJSONIsOneDocumentWithoutProgress(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	r := run(t, root, nil, "keep", "--json")
	if r.code != ExitOK {
		t.Fatalf("keep --json: %+v", r)
	}
	var doc struct {
		Schema   string          `json:"schema"`
		Keeper   json.RawMessage `json:"keeper"`
		Combined struct {
			Ran    bool `json:"ran"`
			Passed bool `json:"passed"`
		} `json:"combined"`
	}
	dec := json.NewDecoder(strings.NewReader(r.stdout))
	if err := dec.Decode(&doc); err != nil {
		t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
	}
	if dec.More() {
		t.Errorf("stdout holds more than one document:\n%s", r.stdout)
	}
	if doc.Schema != "mill/keep@1" || len(doc.Keeper) == 0 || string(doc.Keeper) == "null" || !doc.Combined.Ran || !doc.Combined.Passed {
		t.Errorf("document = %+v\n%s", doc, r.stdout)
	}
	var k map[string]json.RawMessage
	if err := json.Unmarshal(doc.Keeper, &k); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"sync", "rebased", "resolved_rerere", "resolved_agent", "fixed", "blocked", "republished", "needs_republish", "skipped"} {
		if _, ok := k[f]; !ok {
			t.Errorf("keeper lacks %q:\n%s", f, r.stdout)
		}
	}
	var q map[string]json.RawMessage
	if err := json.Unmarshal(k["queue"], &q); err != nil {
		t.Fatalf("keeper.queue: %v\n%s", err, r.stdout)
	}
	for _, f := range []string{"published", "waiting"} {
		if v := strings.Join(strings.Fields(string(q[f])), ""); v != "[]" {
			t.Errorf("keeper.queue.%s = %s, want []", f, q[f])
		}
	}
}

func TestKeepRunsItsPassWhileAnotherHolderHasTheLock(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	lock, err := runlock.Acquire(project.PathsAt(root).RunLock)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()
	r := run(t, root, nil, "keep")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Combined check: passed") {
		t.Fatalf("keep with held lock: %+v", r)
	}
	assertNoClaims(t, root)
}

func TestKeepReportsBusyTaskAndLeavesItUnchanged(t *testing.T) {
	t.Parallel()
	root, bare := chainPublished(t, true)
	ctx := context.Background()
	s := openTestStore(t, root)
	oldChild, _ := s.GetBranch(ctx, "g2/b")
	w := startBusyAttempt(t, root, "g2/b")
	f := forge(t, bare)
	mergeReview(t, f, "g2/a")
	lock, err := runlock.Acquire(project.PathsAt(root).RunLock)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Release()

	r := run(t, root, nil, "keep")
	if r.code != ExitError || !strings.Contains(r.stdout, "Busy (being worked on; run `mill keep` again later):\n  g2/b  "+w.doing) {
		t.Fatalf("keep: %+v", r)
	}
	if tk, _ := s.GetTask(ctx, "g2/a"); tk.Status != store.TaskLanded {
		t.Errorf("g2/a status = %s, want landed", tk.Status)
	}
	if got, _ := s.GetBranch(ctx, "g2/b"); got.HeadSHA != oldChild.HeadSHA || got.Base != oldChild.Base || got.BaseSHA != oldChild.BaseSHA {
		t.Errorf("busy g2/b branch changed: %+v, was %+v", got, oldChild)
	}
	w.assertUntouched(t)

	r = run(t, root, nil, "keep", "--json")
	var doc struct {
		Keeper struct {
			Sync struct {
				Busy []struct {
					TaskID string `json:"task_id"`
					Doing  string `json:"doing"`
				} `json:"busy"`
			} `json:"sync"`
			Busy []json.RawMessage `json:"busy"`
		} `json:"keeper"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("keep --json: %v\n%+v", err, r)
	}
	if r.code != ExitError || len(doc.Keeper.Sync.Busy) != 1 || doc.Keeper.Sync.Busy[0].TaskID != "g2/b" ||
		doc.Keeper.Sync.Busy[0].Doing != w.doing || doc.Keeper.Busy == nil {
		t.Fatalf("keep --json: %+v", r)
	}
	w.assertUntouched(t)
	assertNoClaims(t, root)
}

// kwsStoreFiles returns the bytes of root's store files (the database and its journals).
func kwsStoreFiles(t *testing.T, root string) map[string]string {
	t.Helper()
	db := project.PathsAt(root).DB
	out := map[string]string{}
	for _, p := range []string{db, db + "-wal", db + "-shm", db + "-journal"} {
		b, err := os.ReadFile(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		out[p] = string(b)
	}
	if len(out) == 0 {
		t.Fatalf("no store files at %s", db)
	}
	return out
}

func TestKeepWatchSaysUseRun(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	before := kwsStoreFiles(t, root)
	for _, args := range [][]string{
		{"keep", "--watch"},
		{"keep", "g1", "--watch"},
		{"keep", "--watch", "--interval", "1m"},
		{"keep", "g1", "--json", "-watch=true"},
	} {
		r := run(t, root, nil, args...)
		if r.code != ExitUsage {
			t.Errorf("%v exited %d, want %d (usage): %+v", args, r.code, ExitUsage, r)
		}
		if !strings.Contains(r.stderr, "--watch is removed") || !strings.Contains(r.stderr, "`mill run`") {
			t.Errorf("%v stderr does not say to use `mill run`:\n%s", args, r.stderr)
		}
		if r.stdout != "" {
			t.Errorf("%v printed to stdout:\n%s", args, r.stdout)
		}
	}
	after := kwsStoreFiles(t, root)
	if len(after) != len(before) {
		t.Errorf("store files changed from %d to %d", len(before), len(after))
	}
	for p, b := range before {
		if after[p] != b {
			t.Errorf("%s changed after mill keep --watch", p)
		}
	}
	if ws := cwrWatches(t, root); len(ws) != 0 {
		t.Errorf("keeper watches = %+v, want none", ws)
	}
}

func TestKeepHasNoIntervalFlag(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	r := run(t, root, nil, "keep", "--interval", "1m")
	if r.code != ExitUsage || !strings.Contains(r.stderr, "interval") {
		t.Errorf("keep --interval 1m: %+v, want a usage error naming the unknown flag", r)
	}
	if strings.Contains(keepUsage, "watch") || strings.Contains(keepUsage, "interval") {
		t.Errorf("usage %q names a watch flag", keepUsage)
	}
	var out, errb bytes.Buffer
	if code := Run(context.Background(), Env{Stdout: &out, Stderr: &errb, Dir: t.TempDir()}, []string{"keep", "--help"}); code != ExitOK {
		t.Fatalf("keep --help = %d\n%s", code, &errb)
	}
	help := out.String() + errb.String()
	if strings.Contains(help, "-watch") || strings.Contains(help, "-interval") {
		t.Errorf("keep --help names a watch flag:\n%s", help)
	}
}

func TestKeepSingleRecordsNoWatch(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	if r := run(t, root, nil, "keep"); r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	if ws := cwrWatches(t, root); len(ws) != 0 {
		t.Errorf("keeper watches = %+v, want none after a single keep", ws)
	}
}

func TestKeepCombinedReportsCulpritAndPartner(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "! { test -f a.txt && test -f b.txt; }")
	r := run(t, root, nil, "keep", "--combined")
	if r.code != ExitOK {
		t.Fatalf("keep --combined: %+v", r)
	}
	for _, want := range []string{"Combined check: failed", "culprit: g2/b", "partner: g2/a",
		"probe 1 [g2/a g2/b]: red", "probe 2 [base]: green"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("output missing %q:\n%s", want, r.stdout)
		}
	}
	if strings.Contains(r.stdout, "red with the base alone") || strings.Contains(r.stdout, "several") {
		t.Errorf("output states another verdict besides the pair:\n%s", r.stdout)
	}
}

func TestKeepPrintsOneCombinedVerdictWithProbes(t *testing.T) {
	t.Parallel()
	probes := []keeper.ProbeSummary{
		{Branches: []string{"g/a", "g/b", "g/c"}, Result: "red"},
		{Branches: []string{}, Result: "green"},
		{Branches: []string{"g/a"}, Result: "red", Note: "green on re-run"},
		{Branches: []string{"g/b"}, Result: "red", Note: "fails on base too"},
		{Branches: []string{"g/c"}, Result: "green"},
	}
	verdicts := []string{"red on top of its dependencies with the base", "partner: ", "red only together with several of"}
	for _, tc := range []struct {
		name string
		res  keeper.CombinedResult
		want string
	}{
		{"alone", keeper.CombinedResult{Verdict: "alone"}, "  red on top of its dependencies with the base\n"},
		{"pair", keeper.CombinedResult{Verdict: "pair", Partner: "g/a", With: []string{"g/a"}}, "  partner: g/a\n"},
		{"several", keeper.CombinedResult{Verdict: "several", With: []string{"g/a", "g/b"}},
			"  red only together with several of g/a, g/b, never with one alone\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := tc.res
			c.Ran, c.Culprit, c.Failed, c.Probes = true, "g/c", "  check failed", probes
			c.Branches = []string{"g/a", "g/b", "g/c"}
			var out bytes.Buffer
			printKeep(&out, nil, c)
			got := out.String()
			want := "Combined check: failed.\n  culprit: g/c\n" + tc.want +
				"    probe 1 [g/a g/b g/c]: red\n" +
				"    probe 2 [base]: green\n" +
				"    probe 3 [g/a]: red (green on re-run)\n" +
				"    probe 4 [g/b]: red (fails on base too)\n" +
				"    probe 5 [g/c]: green\n" +
				"  failed:   check failed\n"
			if !strings.Contains(got, want) {
				t.Fatalf("output:\n%s\nwant it to contain:\n%s", got, want)
			}
			n := 0
			for _, v := range verdicts {
				n += strings.Count(got, v)
			}
			if n != 1 {
				t.Fatalf("output states %d verdicts, want exactly one:\n%s", n, got)
			}
			if strings.Contains(got, "red with the base alone") {
				t.Fatalf("output has the old alone wording:\n%s", got)
			}
		})
	}
}

func TestKeepUnknownGoalListsGoals(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	r := run(t, root, nil, "keep", "nope")
	if r.code != ExitError || !strings.Contains(r.stderr, `unknown goal "nope"`) || !strings.Contains(r.stderr, "g1, g2") {
		t.Fatalf("keep nope: %+v", r)
	}
}

func TestHelpListsKeep(t *testing.T) {
	t.Parallel()
	r := run(t, t.TempDir(), nil, "help")
	if !strings.Contains(r.stdout, "keep ") {
		t.Errorf("help lacks keep:\n%s", r.stdout)
	}
}

func TestKeepReusesCombinedResultUnlessCombinedFlagForcesIt(t *testing.T) {
	t.Parallel()
	counter := filepath.Join(t.TempDir(), "gate-runs")
	root := keepRepo(t, "echo x >> "+counter)
	gateRuns := func() int {
		b, err := os.ReadFile(counter)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(b), "x\n")
	}
	type doc struct {
		Combined struct {
			Ran    bool `json:"ran"`
			Passed bool `json:"passed"`
			Cached bool `json:"cached"`
		} `json:"combined"`
	}
	keepJSON := func(args ...string) doc {
		t.Helper()
		r := run(t, root, nil, append([]string{"keep", "--json"}, args...)...)
		if r.code != ExitOK {
			t.Fatalf("keep %v: %+v", args, r)
		}
		var d doc
		if err := json.Unmarshal([]byte(r.stdout), &d); err != nil {
			t.Fatalf("stdout is not JSON: %v\n%s", err, r.stdout)
		}
		return d
	}

	before := gateRuns()
	if d := keepJSON(); !d.Combined.Ran || !d.Combined.Passed || d.Combined.Cached {
		t.Fatalf("first keep = %+v", d)
	}
	first := gateRuns()
	if first == before {
		t.Fatal("first keep did not run the gate")
	}

	d := keepJSON()
	if !d.Combined.Passed || !d.Combined.Cached {
		t.Errorf("second keep = %+v, want cached green", d)
	}
	if n := gateRuns(); n != first {
		t.Errorf("second keep ran the gate (%d -> %d runs)", first, n)
	}
	r := run(t, root, nil, "keep")
	if r.code != ExitOK || !strings.Contains(r.stdout, "cached") {
		t.Errorf("summary lacks cached note: %+v", r)
	}
	if n := gateRuns(); n != first {
		t.Errorf("plain keep ran the gate (%d -> %d runs)", first, n)
	}

	d = keepJSON("--combined")
	if !d.Combined.Ran || d.Combined.Cached {
		t.Errorf("keep --combined = %+v, want a fresh run", d)
	}
	// The forced check's gate reuses the recorded pass of the same merged tree.
	if n := gateRuns(); n != first {
		t.Errorf("keep --combined re-ran the commands of a merged tree whose pass is recorded (%d -> %d runs)", first, n)
	}
}
