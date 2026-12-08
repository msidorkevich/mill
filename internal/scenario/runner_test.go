package scenario

import (
	"context"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// scnStepCount is how many random steps a seed runs before the final keeper pass and merge
// check.
const scnStepCount = 24

// scnSeedBase is the first seed MILL_SCENARIO_SEEDS=N runs: N seeds from a fixed base, so a
// run never depends on the time.
const scnSeedBase int64 = 7_800_000

// scnSeeds are the seeds TestScenarioSeeds always runs: the seeds regression tests pin, plus
// at most two others, so the package stays within a few tens of seconds. Seeds 7800000-7800329
// ran with no violation when the harness was first run.
var scnSeeds = []int64{scnSeedBase, scnSeedBase + 1}

// scnPublished are the tasks the world publishes when it is built: the ones with a pull
// request to merge and a published commit for CI to judge.
var scnPublished = []string{"a", "b", "c", "e"}

// scnOp is one step of a scenario: an operator step on a task (mergePR, mergeDuringRecheck,
// ciRed, ciGreen) or a step without one (pushToMaster, sync, keeperPass, mergeCheck).
type scnOp struct {
	Kind string
	Task string
}

func (o scnOp) String() string {
	if o.Task == "" {
		return o.Kind
	}
	return o.Kind + " " + o.Task
}

// scnIsPass reports whether the step is a sync, keeper pass or merge check.
func (o scnOp) scnIsPass() bool {
	return o.Kind == "sync" || o.Kind == "keeperPass" || o.Kind == "mergeCheck"
}

// scnPlan picks the steps of seed with math/rand seeded by it and nothing else, so the same
// seed always gives the same steps: n random steps, then a final keeper pass and merge check.
// Merges come in any order (a child before its parent too), sometimes several before one
// pass; mergeDuringRecheck is always followed by the sync or keeper pass it fires in. CI turns
// red and green, and merges happen, only on the tasks published when the world is built (a, b,
// c, e): the fan-in task d is never published (the world publishes manually and no pass
// publishes it), so it has no pull request to merge.
func scnPlan(seed int64, n int) []scnOp {
	rng := rand.New(rand.NewSource(seed))
	var ops []scnOp
	merged := map[string]bool{}
	mergeable := func() []string {
		var ts []string
		for _, l := range scnPublished {
			if !merged[l] {
				ts = append(ts, l)
			}
		}
		return ts
	}
	pass := func() scnOp {
		return scnOp{Kind: []string{"sync", "keeperPass", "mergeCheck"}[rng.Intn(3)]}
	}
	add := func(o scnOp) {
		ops = append(ops, o)
		if o.Kind == "mergePR" {
			merged[o.Task] = true
		}
	}
	for len(ops) < n {
		ts := mergeable()
		switch c := rng.Intn(10); {
		case c <= 1 && len(ts) > 0:
			add(scnOp{Kind: "mergePR", Task: ts[rng.Intn(len(ts))]})
		case c == 2 && len(ts) > 1:
			rng.Shuffle(len(ts), func(i, j int) { ts[i], ts[j] = ts[j], ts[i] })
			for _, l := range ts[:2+rng.Intn(len(ts)-1)] {
				add(scnOp{Kind: "mergePR", Task: l})
			}
			add(pass())
		case c == 3 && len(ts) > 0:
			add(scnOp{Kind: "mergeDuringRecheck", Task: ts[rng.Intn(len(ts))]})
			add(scnOp{Kind: []string{"sync", "keeperPass"}[rng.Intn(2)]})
		case c == 4:
			add(scnOp{Kind: []string{"ciRed", "ciGreen"}[rng.Intn(2)], Task: scnPublished[rng.Intn(len(scnPublished))]})
		case c == 5:
			add(scnOp{Kind: "pushToMaster"})
		default:
			add(pass())
		}
	}
	ops = ops[:n]
	return append(ops, scnOp{Kind: "keeperPass"}, scnOp{Kind: "mergeCheck"})
}

// scnApply runs one step on the world.
func (w *world) scnApply(o scnOp) error {
	switch o.Kind {
	case "mergePR":
		return w.mergePR(o.Task)
	case "mergeDuringRecheck":
		return w.mergeDuringRecheck(o.Task)
	case "ciRed":
		return w.ciRed(o.Task)
	case "ciGreen":
		return w.ciGreen(o.Task)
	case "pushToMaster":
		return w.pushToMaster()
	case "sync":
		return w.sync()
	case "keeperPass":
		return w.keeperPass()
	case "mergeCheck":
		return w.mergeCheck()
	}
	err := fmt.Errorf("the scenario has no step %q", o.Kind)
	w.record(o.String(), nil, err)
	return err
}

// scnMergedPRs lists the tasks whose pull requests the forge has merged, from its state files.
func (w *world) scnMergedPRs() ([]string, error) {
	byKey := map[string]string{}
	for _, id := range w.ids {
		byKey[prKey(publish.ReviewRef(id))] = id
	}
	dir := filepath.Join(w.state, "prs")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("read the forge's pull requests: %w", err)
	}
	var merged []string
	for _, e := range ents {
		key, ok := strings.CutSuffix(e.Name(), ".state")
		if !ok {
			continue
		}
		id, ok := byKey[key]
		if !ok {
			return nil, fmt.Errorf("the forge has pull request %s of no task of the world", key)
		}
		st, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			return nil, fmt.Errorf("read the state of pull request %s: %w", key, err)
		}
		if strings.TrimSpace(string(st)) == "merged" {
			merged = append(merged, id)
		}
	}
	slices.Sort(merged)
	return merged, nil
}

// scnTreeReader reads the tree of a commit from the bare remote, caching what it read.
func (w *world) scnTreeReader() func(sha string) (string, error) {
	cache := map[string]string{}
	return func(sha string) (string, error) {
		if tr, ok := cache[sha]; ok {
			return tr, nil
		}
		tr, err := w.git(w.bare, "rev-parse", "--verify", "-q", sha+"^{tree}")
		if err != nil {
			return "", fmt.Errorf("the remote has no commit %s: %w", sha, err)
		}
		cache[sha] = tr
		return tr, nil
	}
}

// scnCheck runs every invariant over the goal's events and returns the violations, plus the
// error of the last step when it was not a keeper pass (invariant 5 reports those): a failed
// step is never taken for a successful one.
func (w *world) scnCheck(evs []store.Event, passes []scnPass, tree func(string) (string, error)) []string {
	tasks := make([]string, 0, len(w.ids))
	for _, id := range w.ids {
		tasks = append(tasks, id)
	}
	slices.Sort(tasks)
	var v []string
	v = append(v, scnInvNoPushAfterLand(evs)...)
	v = append(v, scnInvPublishedTrees(evs, tree)...)
	v = append(v, scnInvNoBlockAfterLand(evs)...)
	v = append(v, scnInvMergedLanded(evs, tasks, passes)...)
	v = append(v, scnInvKeeperPassErrors(w.steps)...)
	if n := len(w.steps); n > 0 && w.steps[n-1].Name != "keeperPass" {
		if err := scnWithoutArmedNotRun(w.steps[n-1].Err); err != nil {
			v = append(v, fmt.Sprintf("step %d %s failed: %v", n, w.steps[n-1].Name, err))
		}
	}
	return v
}

// scnReport describes a failed seed: the seed, the numbered steps so far with their errors,
// the violations and the command that replays the seed.
func scnReport(seed int64, steps []scnStep, violations []string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d: %d violation(s) after step %d\nsteps:\n", seed, len(violations), len(steps))
	for i, st := range steps {
		fmt.Fprintf(&b, "  %d. %s", i+1, st.Name)
		if st.Err != nil {
			fmt.Fprintf(&b, " (error: %v)", st.Err)
		}
		b.WriteString("\n")
	}
	b.WriteString("violations:\n")
	for _, v := range violations {
		fmt.Fprintf(&b, "  - %s\n", v)
	}
	fmt.Fprintf(&b, "replay: MILL_SCENARIO_SEED=%d go test -run TestScenarioSeeds ./internal/scenario/", seed)
	return b.String()
}

// scnRun builds a world, runs the steps seed picks and checks every invariant after every
// step. On a violation it fails with the seed, the steps so far, the violations and the
// replay command.
func scnRun(t *testing.T, seed int64, steps int) {
	t.Helper()
	w := scnWorld(t)
	if _, report := w.scnExplore(seed, scnPlan(seed, steps), w.scnApply); report != "" {
		t.Fatal(report)
	}
}

// scnExplore runs ops on the world with apply and checks every invariant after every step. It
// returns how many steps it checked and, on the first violation, the failure report: the seed,
// the numbered steps so far, the violations, the replay command and the output of the passes.
// The report is empty when every step met every invariant.
func (w *world) scnExplore(seed int64, ops []scnOp, apply func(scnOp) error) (checked int, report string) {
	tree := w.scnTreeReader()
	var passes []scnPass
	fail := func(violations ...string) string {
		return fmt.Sprintf("%s\noutput of the passes:\n%s\nstderr:\n%s", scnReport(seed, w.steps, violations), w.out.String(), w.errs.String())
	}
	for i, op := range ops {
		before, err := w.scnMergedPRs()
		if err != nil {
			return checked, fail(fmt.Sprintf("before step %d %s: %v", i+1, op, err))
		}
		_ = apply(op) // the step's error is on w.steps; scnCheck reports it
		evs, err := w.events()
		if err != nil {
			return checked, fail(fmt.Sprintf("after step %d %s: read the goal's events: %v", i+1, op, err))
		}
		if op.scnIsPass() {
			var end int64
			if len(evs) > 0 {
				end = evs[len(evs)-1].Seq
			}
			passes = append(passes, scnPass{Step: i + 1, Name: op.String(), Merged: before, EndSeq: end})
		}
		checked++
		if v := w.scnCheck(evs, passes, tree); len(v) > 0 {
			return checked, fail(v...)
		}
	}
	return checked, ""
}

func TestScenarioSeeds(t *testing.T) {
	seeds := scnSeeds
	if s := os.Getenv("MILL_SCENARIO_SEED"); s != "" {
		seed, err := strconv.ParseInt(s, 10, 64)
		if err != nil {
			t.Fatalf("MILL_SCENARIO_SEED=%q is not a seed: %v; set it to an integer", s, err)
		}
		seeds = []int64{seed}
	} else if s := os.Getenv("MILL_SCENARIO_SEEDS"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			t.Fatalf("MILL_SCENARIO_SEEDS=%q is not a number of seeds; set it to a whole number", s)
		}
		base := scnSeedBase
		if b := os.Getenv("MILL_SCENARIO_SEED_BASE"); b != "" {
			base, err = strconv.ParseInt(b, 10, 64)
			if err != nil {
				t.Fatalf("MILL_SCENARIO_SEED_BASE=%q is not a seed: %v; set it to an integer, the first seed MILL_SCENARIO_SEEDS=N runs", b, err)
			}
		}
		seeds = slices.Clone(seeds)
		for i := range n {
			seeds = append(seeds, base+int64(i))
		}
	}
	if len(seeds) == 0 {
		t.Log("no seeds to run: set MILL_SCENARIO_SEEDS=N to run N seeds or MILL_SCENARIO_SEED=<seed> to replay one")
		return
	}
	for _, seed := range seeds {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			t.Parallel()
			scnRun(t, seed, scnStepCount)
		})
	}
}

func TestScenarioStepsDependOnlyOnSeed(t *testing.T) {
	kinds := map[string]bool{}
	childFirst := false
	for seed := scnSeedBase; seed < scnSeedBase+50; seed++ {
		ops := scnPlan(seed, scnStepCount)
		if again := scnPlan(seed, scnStepCount); !reflect.DeepEqual(ops, again) {
			t.Fatalf("seed %d gave two step lists:\n%v\n%v", seed, ops, again)
		}
		if len(ops) != scnStepCount+2 || ops[len(ops)-2] != (scnOp{Kind: "keeperPass"}) || ops[len(ops)-1] != (scnOp{Kind: "mergeCheck"}) {
			t.Fatalf("seed %d: steps %v, want %d steps ending with keeperPass, mergeCheck", seed, ops, scnStepCount+2)
		}
		seen := map[string]bool{}
		for i, o := range ops {
			kinds[o.Kind] = true
			if o.Kind == "mergePR" {
				if (o.Task == "b" && !seen["a"]) || (o.Task == "c" && !seen["b"]) {
					childFirst = true
				}
				seen[o.Task] = true
			}
			if o.Kind == "mergeDuringRecheck" && i+1 < len(ops) && ops[i+1].Kind != "sync" && ops[i+1].Kind != "keeperPass" {
				t.Errorf("seed %d: step %d %s is followed by %s, not the sync or keeper pass it fires in", seed, i+1, o, ops[i+1])
			}
		}
	}
	for _, k := range []string{"mergePR", "mergeDuringRecheck", "ciRed", "ciGreen", "pushToMaster", "sync", "keeperPass", "mergeCheck"} {
		if !kinds[k] {
			t.Errorf("no seed of 50 picks a %s step", k)
		}
	}
	if !childFirst {
		t.Error("no seed of 50 merges a child before its parent")
	}
	if reflect.DeepEqual(scnPlan(1, scnStepCount), scnPlan(2, scnStepCount)) {
		t.Error("seeds 1 and 2 gave the same steps")
	}
}

func TestScenarioReportNamesSeedStepsAndReplay(t *testing.T) {
	got := scnReport(42, []scnStep{{Name: "mergePR c"}, {Name: "keeperPass", Err: fmt.Errorf("g/b changed under the pass")}},
		[]string{"invariant 5: step 2 keeper.Pass returned an error: g/b changed under the pass"})
	for _, want := range []string{"seed 42", "  1. mergePR c\n", "  2. keeperPass (error: g/b changed under the pass)\n",
		"  - invariant 5: step 2 keeper.Pass returned an error: g/b changed under the pass\n",
		"MILL_SCENARIO_SEED=42 go test -run TestScenarioSeeds ./internal/scenario/"} {
		if !strings.Contains(got, want) {
			t.Errorf("report does not contain %q:\n%s", want, got)
		}
	}
}

func TestScenarioRunChecksEveryStepOfASeed(t *testing.T) {
	w := scnWorld(t)
	const seed = scnSeedBase
	ops := scnPlan(seed, 4)
	checked, report := w.scnExplore(seed, ops, w.scnApply)
	if report != "" {
		t.Fatalf("seed %d broke an invariant:\n%s", seed, report)
	}
	if checked != len(ops) {
		t.Fatalf("checked the invariants after %d steps of %d: %v", checked, len(ops), ops)
	}
	if len(w.steps) != len(ops) {
		t.Fatalf("the world ran %d steps, want the %d of the seed: %v", len(w.steps), len(ops), w.steps)
	}
	for i, op := range ops {
		if w.steps[i].Name != op.String() {
			t.Errorf("step %d ran %q, want %q", i+1, w.steps[i].Name, op)
		}
	}
}

func TestScenarioRunReportsAViolationWithSeedStepsAndReplay(t *testing.T) {
	w := scnWorld(t)
	ctx := context.Background()
	// republishAfterLand records a task-published event for the task in the world's store, as
	// a publish of the task's last published sha would after the task landed.
	apply := func(o scnOp) error {
		if o.Kind != "republishAfterLand" {
			return w.scnApply(o)
		}
		err := func() error {
			id, err := w.id(o.Task)
			if err != nil {
				return err
			}
			evs, err := w.events()
			if err != nil {
				return err
			}
			var sha string
			for _, ev := range evs {
				var d store.TaskPublishedData
				if ev.Kind == "task-published" && ev.TaskID == id && json.Unmarshal(ev.Data, &d) == nil {
					sha = d.SHA
				}
			}
			if sha == "" {
				return fmt.Errorf("%s was never published", id)
			}
			_, err = w.s.AppendEvent(ctx, "task-published", w.goal, id, store.TaskPublishedData{SHA: sha, Remote: "origin", Ref: publish.ReviewRef(id)})
			return err
		}()
		w.record(o.String(), nil, err)
		return err
	}
	ops := []scnOp{{Kind: "mergePR", Task: "a"}, {Kind: "mergeCheck"}, {Kind: "republishAfterLand", Task: "a"}, {Kind: "keeperPass"}}
	checked, report := w.scnExplore(99, ops, apply)
	if checked != 3 {
		t.Fatalf("stopped after %d checked steps, want 3 (the republish after the land):\n%s", checked, report)
	}
	for _, want := range []string{"seed 99: ", "  1. mergePR a\n", "  2. mergeCheck\n", "  3. republishAfterLand a\n",
		"invariant 1: task-published event ", "pushes " + w.ids["a"] + " after its task-landed event",
		"replay: MILL_SCENARIO_SEED=99 go test -run TestScenarioSeeds ./internal/scenario/"} {
		if !strings.Contains(report, want) {
			t.Errorf("report does not contain %q:\n%s", want, report)
		}
	}
	if strings.Contains(report, "4. keeperPass") {
		t.Errorf("the run went on past the violation:\n%s", report)
	}
}
