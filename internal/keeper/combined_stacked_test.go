package keeper

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// cstTask is one verified task of cstSetup: its branch adds file, and starts from the head of
// the branch of dep (a local id listed earlier) when dep is set.
type cstTask struct {
	local, file, dep string
}

// cstSetup is combinedSetup with dependencies: a task with a dep depends on it in the plan and
// its branch is stacked on the dep's branch.
func cstSetup(t *testing.T, checkCmd string, tasks []cstTask) *combinedEnv {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	root, _ := filepath.EvalSymlinks(t.TempDir())
	git(t, root, "init", "-q", "-b", "main")
	if err := os.WriteFile(filepath.Join(root, ".gitignore"), []byte(".mill/\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	git(t, root, "add", ".gitignore")
	base := writeCommit(t, root, "shared.txt", original, "init")
	bare := filepath.Join(t.TempDir(), "remote.git")
	git(t, root, "init", "-q", "--bare", bare)
	git(t, root, "remote", "add", "origin", bare)
	git(t, root, "push", "-q", "origin", "main")
	git(t, root, "fetch", "-q", "origin")

	paths := project.PathsAt(root)
	if err := os.MkdirAll(paths.Runs, 0o755); err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(ctx, paths.DB, store.Options{Now: func() time.Time { return time.Unix(0, 0) }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	pl := plan.Plan{Goal: "stacked"}
	for _, x := range tasks {
		deps := []string{}
		if x.dep != "" {
			deps = []string{x.dep}
		}
		pl.Tasks = append(pl.Tasks, taskspec.Spec{ID: x.local, Title: "Task " + x.local, Kind: "implement",
			Spec: "add " + x.file, Acceptance: []string{x.file + " exists"}, Owns: []string{}, DependsOn: deps, Size: "S"})
	}
	raw, _ := json.Marshal(pl)
	g, err := s.CreateGoal(ctx, "stacked", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	e := &combinedEnv{root: root, goal: g.ID, wtRoot: t.TempDir(), out: &bytes.Buffer{}}
	heads := map[string]string{}
	for _, x := range tasks {
		id := store.TaskID(g.ID, x.local)
		start := base
		if x.dep != "" {
			start = heads[x.dep]
		}
		wt := filepath.Join(t.TempDir(), x.local)
		name := "mill/" + id
		git(t, root, "worktree", "add", "-q", "-b", name, wt, start)
		head := writeCommit(t, wt, x.file, "x\n", "add "+x.file)
		heads[x.local] = head
		if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: name, Base: "main", BaseSHA: base, StartSHA: start,
			HeadSHA: head, GateSHA: head, Worktree: wt}); err != nil {
			t.Fatal(err)
		}
		storetest.SetStatus(t, s, id, store.TaskVerified)
		e.ids = append(e.ids, id)
	}
	cfg := config.Default()
	cfg.PublishStacked = true // these tests publish children stacked on their parents' reviews
	cfg.CheckCmd = checkCmd
	cfg.WorktreeRoot = e.wtRoot
	cfg.GateTimeout = config.Duration{Duration: commandTimeout}
	cfg.HookTimeout = config.Duration{Duration: commandTimeout}
	e.o = Options{Store: s, Cfg: cfg, Paths: paths, Host: host.NewExec(), Out: e.out}
	return e
}

// cstNotes returns the probes of res that carry note.
func cstNotes(res CombinedResult, note string) []ProbeSummary {
	var out []ProbeSummary
	for _, p := range res.Probes {
		if p.Note == note {
			out = append(out, p)
		}
	}
	return out
}

func TestCombinedCheckDoesNotBlameStackedDocsBranchForDependencyClash(t *testing.T) {
	t.Parallel()
	// c only adds docs, on top of a; a clashes with b. Merge order: a, c, b.
	e := cstSetup(t, "! { test -f a.txt && test -f b.txt; }", []cstTask{
		{local: "a", file: "a.txt"}, {local: "c", file: "docs.md", dep: "a"}, {local: "b", file: "b.txt"}})
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	a, c, b := e.ids[0], e.ids[1], e.ids[2]
	if !slices.Equal(res.Branches, []string{a, c, b}) {
		t.Fatalf("branches = %v, want %v", res.Branches, []string{a, c, b})
	}
	if res.Passed || (res.Culprit != a && res.Culprit != b) || res.Culprit == c || res.Partner == c {
		t.Fatalf("result = %+v, want a culprit among %s and %s, never %s\nlog:\n%s", res, a, b, c, e.out)
	}
	if res.Verdict != "pair" || !slices.Contains([]string{a, b}, res.Partner) {
		t.Fatalf("verdict = %q partner = %q, want the pair of %s and %s\nlog:\n%s", res.Verdict, res.Partner, a, b, e.out)
	}
	for _, p := range res.Probes {
		if slices.Contains(p.Branches, c) && !slices.Contains(p.Branches, a) {
			t.Fatalf("probe %v merges %s without its dependency %s\nlog:\n%s", p.Branches, c, a, e.out)
		}
	}
	e.assertNoThrowaway(t)
}

func TestCombinedCheckIgnoresProbeThatFailsOnceForUnrelatedFlake(t *testing.T) {
	t.Parallel()
	// a and b clash every time. A probe with a but not b fails once, recorded in the counter
	// file; counted, that would make a the culprit alone.
	counter := filepath.Join(t.TempDir(), "flakes")
	check := "if [ -f a.txt ] && [ ! -f b.txt ] && [ ! -s '" + counter + "' ]; then echo 1 >> '" + counter + "'; exit 1; fi; " +
		"! { test -f a.txt && test -f b.txt; }"
	e := combinedSetup(t, check, []string{"a", "b", "c"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	a, b := e.ids[0], e.ids[1]
	if res.Passed || res.Verdict != "pair" || res.Culprit != b || res.Partner != a {
		t.Fatalf("result = %+v, want culprit %s partner %s\nlog:\n%s", res, b, a, e.out)
	}
	raw, err := os.ReadFile(counter)
	if err != nil || strings.Count(string(raw), "1\n") != 1 {
		t.Fatalf("the flake did not fail exactly once (counter %q, %v)\nlog:\n%s", raw, err, e.out)
	}
	if got := cstNotes(res, noteRerunGreen); len(got) != 1 || slices.Contains(got[0].Branches, b) || got[0].Result != "red" {
		t.Fatalf("probes green on re-run = %+v, want the one flaky probe\nprobes: %+v", got, res.Probes)
	}
}

func TestCombinedCheckIgnoresTestThatAlsoFailsOnBase(t *testing.T) {
	t.Parallel()
	// TestBase fails everywhere, the base included; TestClash fails when a and b are merged.
	check := `echo "--- FAIL: TestBase (0.00s)"; if [ -f a.txt ] && [ -f b.txt ]; then echo "--- FAIL: TestClash (0.00s)"; fi; exit 1`
	e := combinedSetup(t, check, []string{"a", "b", "c"}, nil)
	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	a, b := e.ids[0], e.ids[1]
	if res.Passed || res.Verdict != "pair" || res.Culprit != b || res.Partner != a {
		t.Fatalf("result = %+v, want culprit %s partner %s\nlog:\n%s", res, b, a, e.out)
	}
	var bases int
	for _, p := range res.Probes {
		if len(p.Branches) == 0 {
			bases++
			if p.Result != "red" {
				t.Fatalf("base probe = %+v, want red", p)
			}
		}
	}
	if bases != 1 {
		t.Fatalf("base probes = %d, want 1\nprobes: %+v", bases, res.Probes)
	}
	onBase := cstNotes(res, noteOnBase)
	if len(onBase) == 0 {
		t.Fatalf("no probe noted as failing on base too\nprobes: %+v\nlog:\n%s", res.Probes, e.out)
	}
	for _, p := range onBase {
		if slices.Contains(p.Branches, a) && slices.Contains(p.Branches, b) {
			t.Fatalf("probe %v with the clash was explained by the base", p.Branches)
		}
	}
}

func TestCombinedCheckReportStatesOneVerdict(t *testing.T) {
	t.Parallel()
	// Red only with all three: c is red with several of the earlier branches, never one alone.
	e := combinedSetup(t, "! { test -f a.txt && test -f b.txt && test -f c.txt; }", []string{"a", "b", "c"}, nil)
	ctx := context.Background()
	res, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatalf("Combined: %v\nlog:\n%s", err, e.out)
	}
	a, b, c := e.ids[0], e.ids[1], e.ids[2]
	raw, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Verdict string         `json:"verdict"`
		Culprit string         `json:"culprit"`
		Partner string         `json:"partner"`
		With    []string       `json:"with"`
		Failed  string         `json:"failed"`
		Probes  []ProbeSummary `json:"probes"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Verdict != "several" || doc.Culprit != c || doc.Partner != "" || !slices.Equal(doc.With, []string{a, b}) {
		t.Fatalf("result JSON = %s, want verdict several, culprit %s with %s and %s", raw, c, a, b)
	}
	if strings.Contains(doc.Failed, "base alone") || strings.Contains(doc.Failed, "several") || doc.Failed == "" {
		t.Fatalf("failed = %q, want only what failed", doc.Failed)
	}
	if len(doc.Probes) < 3 || doc.Probes[0].Result != "red" || len(doc.Probes[0].Branches) != 3 {
		t.Fatalf("probes = %+v, want the red probe of all three first", doc.Probes)
	}

	ev, ok, err := e.o.Store.LatestEvent(ctx, "combined-checked")
	if err != nil || !ok {
		t.Fatalf("combined-checked event: %v, %v", ok, err)
	}
	var d struct {
		Result  string         `json:"result"`
		Verdict string         `json:"verdict"`
		Culprit string         `json:"culprit"`
		With    []string       `json:"with"`
		Probes  []ProbeSummary `json:"probes"`
	}
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	if d.Result != "red" || d.Verdict != "several" || d.Culprit != c || !slices.Equal(d.With, []string{a, b}) ||
		len(d.Probes) != len(doc.Probes) {
		t.Fatalf("event = %s, want verdict several and the %d probes", ev.Data, len(doc.Probes))
	}

	log := e.out.String()
	if n := strings.Count(log, "combined check: verdict:"); n != 1 {
		t.Fatalf("verdict lines = %d, want 1\nlog:\n%s", n, log)
	}
	want := "combined check: verdict: " + c + " is red only together with several of " + a + ", " + b + ", never with one alone"
	if !strings.Contains(log, want) || strings.Contains(log, "base alone") {
		t.Fatalf("log lacks %q or states another verdict:\n%s", want, log)
	}
	probeLine := regexp.MustCompile(`(?m)^combined check: probe \d+ \[[^]]*\]: (red|green)( \(.*\))?$`)
	if n := len(probeLine.FindAllString(log, -1)); n != len(res.Probes) {
		t.Fatalf("probe lines = %d, want one per probe (%d)\nlog:\n%s", n, len(res.Probes), log)
	}

	// The cached result states the same verdict.
	cached, err := Combined(ctx, e.o)
	if err != nil {
		t.Fatal(err)
	}
	if !cached.Cached || cached.Verdict != "several" || !slices.Equal(cached.With, []string{a, b}) || len(cached.Probes) != len(res.Probes) {
		t.Fatalf("cached = %+v, want the same verdict and probes", cached)
	}
}
