//go:build e2e

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// opsE2EScript scripts goal g1 (fan-in plan) and the added task g1/d, whose implementer
// waits until its run is cancelled.
const opsE2EScript = `{"tasks": {
  "g1/a": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "a\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/b": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"b.txt": "b\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/c": {"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"c.txt": "c\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]},
  "g1/d": {"implementer": [{"delay_ms": 600000, "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"d.txt": "d\n"}}], "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}
}}`

// opsE2EEditedPlan is the fan-in plan with a new goal title, for `mill plan edit`.
var opsE2EEditedPlan = strings.Replace(fanInPlan, `"goal": "Fan in"`, `"goal": "Fan in, edited"`, 1)

// opsE2ERepo is an initialized repo with a commit on main, the fake runner on opsE2EScript,
// publish = "manual", update and publish hooks, and the fan-in plan as draft goal g1.
func opsE2ERepo(t *testing.T) string {
	t.Helper()
	root := gitRepo(t)
	ctx := context.Background()
	if _, err := gitx.Run(ctx, root, "checkout", "-q", "-b", "main"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
max_parallel = 2
worktree_root = "` + t.TempDir() + `"
publish = "manual"
on_publish = "true"
on_update = "true"
hook_timeout = "` + runwHookTimeout + `"
[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(opsE2EScript), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(ctx, root, "setup"); err != nil {
		t.Fatal(err)
	}
	if r := run(t, root, nil, "plan", "--file", writePlan(t, fanInPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	return root
}

// opsE2EAuto is an Env of mill acting on its own (origin auto), with millisecond polls.
func opsE2EAuto() Env { return opsCmdEnv(store.OpOriginAuto) }

// opsE2ERun runs mill in root with env and fails the test unless it exits with ExitOK.
func opsE2ERun(t *testing.T, root string, env Env, args ...string) result {
	t.Helper()
	r := runEnv(t, root, env, args...)
	if r.code != ExitOK {
		t.Fatalf("%v: %+v", args, r)
	}
	if strings.Contains(r.stderr, "not recorded") {
		t.Fatalf("%v reported a recording failure: %+v", args, r)
	}
	return r
}

// opsE2EStatus returns the status of task id.
func opsE2EStatus(t *testing.T, root, id string) string {
	t.Helper()
	tk, err := openTestStore(t, root).GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

// opsE2EStats returns the document of `mill stats ops --json`.
func opsE2EStats(t *testing.T, root string) statsOpsDoc {
	t.Helper()
	r := opsE2ERun(t, root, opsCmdEnv(""), "stats", "ops", "--json")
	var doc statsOpsDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stats ops --json: %v\n%s", err, r.stdout)
	}
	return doc
}

// opsE2ECounts returns the counts of goal in doc as plain numbers, -1 for a null count.
func opsE2ECounts(t *testing.T, doc statsOpsDoc, goal string) (map[string]int, int) {
	t.Helper()
	for _, row := range doc.Goals {
		if row.Goal != goal {
			continue
		}
		out := map[string]int{}
		for k, n := range row.Counts {
			out[k] = -1
			if n != nil {
				out[k] = *n
			}
		}
		return out, row.Total
	}
	t.Fatalf("stats ops has no goal %s: %+v", goal, doc)
	return nil, 0
}

// opsE2EWantCounts checks that goal counts want[k] for every kind k in want and 0 for every
// other kind, and that its total is the sum.
func opsE2EWantCounts(t *testing.T, root, goal string, want map[string]int) {
	t.Helper()
	got, total := opsE2ECounts(t, opsE2EStats(t, root), goal)
	sum := 0
	for _, k := range store.OpKinds {
		if got[k] != want[k] {
			t.Errorf("goal %s: %s = %d, want %d", goal, k, got[k], want[k])
		}
		sum += want[k]
	}
	if total != sum {
		t.Errorf("goal %s: total = %d, want %d", goal, total, sum)
	}
}

// opsE2EList returns the interventions of `mill stats ops --goal goal --json`.
func opsE2EList(t *testing.T, root, goal string) []statsOpsEntry {
	t.Helper()
	r := opsE2ERun(t, root, opsCmdEnv(""), "stats", "ops", "--goal", goal, "--json")
	var doc statsOpsGoalDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stats ops --goal --json: %v\n%s", err, r.stdout)
	}
	return doc.Interventions
}

// opsE2ECancelledRun starts `mill run args` from the CLI, waits until task blocking is
// running, cancels the run's ctx and waits for it to end.
func opsE2ECancelledRun(t *testing.T, root, blocking string, args ...string) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done, end, out, errb := swuOpsRunAsync(ctx, root, opsCmdEnv(""), append([]string{"run"}, args...)...)
	testenv.EventuallyUntil(t, blocking+" to run", func() bool { return opsE2EStatus(t, root, blocking) == store.TaskRunning }, end)
	cancel()
	code := testenv.ReceiveUntil(t, "the cancelled run to end", done, end)
	if strings.Contains(errb.String(), "not recorded") {
		t.Fatalf("cancelled run = %d reported a recording failure\n%s\n%s", code, out, errb)
	}
}

func TestOpsEveryInterventionKindCountsOnce(t *testing.T) {
	t.Parallel()
	root := opsE2ERepo(t)
	cli := opsCmdEnv("")

	// plan_edit: the draft plan is replaced before approval.
	opsE2ERun(t, root, cli, "plan", "edit", "g1", "--file", writePlan(t, opsE2EEditedPlan))
	opsE2ERun(t, root, cli, "plan", "approve", "g1")
	// Setup run by mill itself: a, b and c are verified; it records nothing.
	opsE2ERun(t, root, opsE2EAuto(), "run", "g1")
	opsE2EWantCounts(t, root, "g1", map[string]int{store.OpPlanEdit: 1})

	// add_task, then run_start and killed: a run started by hand, ended by cancelling its ctx
	// while d runs.
	opsE2ERun(t, root, cli, "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `[]`, `["d.txt"]`))
	opsE2ECancelledRun(t, root, "g1/d", "g1")

	// drop: the cancelled run left d failed; drop takes a blocked task.
	setStatus(t, root, "g1/d", store.TaskBlocked)
	opsE2ERun(t, root, cli, "task", "drop", "g1/d", "-m", "not needed")

	// edit, rebase and retry of the blocked task a.
	setStatus(t, root, "g1/a", store.TaskBlocked)
	opsE2ERun(t, root, cli, "task", "edit", "g1/a", "--file", writeFile(t, editedSpec))
	opsE2ERun(t, root, cli, "task", "rebase", "g1/a")
	if st := opsE2EStatus(t, root, "g1/a"); st != store.TaskBlocked {
		setStatus(t, root, "g1/a", store.TaskBlocked)
	}
	opsE2ERun(t, root, cli, "run", "g1", "--retry-blocked")
	if st := opsE2EStatus(t, root, "g1/a"); st != store.TaskVerified {
		t.Fatalf("g1/a after the retry = %s, want verified", st)
	}

	// hook_run on the approved task a.
	addRemote(t, root)
	opsE2ERun(t, root, opsE2EAuto(), "review", "approve", "g1/a")
	opsE2ERun(t, root, cli, "hook", "run", "g1/a", "--event", "update")

	// sync, and watch_start: only a watch started by hand records it, and no command left
	// starts one, so it goes to the store.
	opsE2ERun(t, root, cli, "sync")
	if err := openTestStore(t, root).RecordOperatorAction(context.Background(), "g1", store.OpWatchStart, store.OpOriginCLI, "", ""); err != nil {
		t.Fatal(err)
	}

	// send_back and reject.
	opsE2ERun(t, root, cli, "review", "changes", "g1/b", "-m", "rename it")
	opsE2ERun(t, root, cli, "review", "reject", "g1/c", "-m", "wrong approach")

	// grant: budget granted to task b; it has no CLI command yet, so it goes to the store.
	if err := openTestStore(t, root).GrantTaskBudget(context.Background(), "g1/b", budget.Limits{USD: 1}, "operator", store.OpOriginCLI); err != nil {
		t.Fatal(err)
	}

	want := map[string]int{}
	for _, k := range store.OpKinds {
		want[k] = 1
	}
	opsE2EWantCounts(t, root, "g1", want)
	doc := opsE2EStats(t, root)
	if doc.Total.Total != len(store.OpKinds) {
		t.Errorf("total row = %d, want %d (one per kind)", doc.Total.Total, len(store.OpKinds))
	}
	for _, k := range store.OpKinds {
		if n := doc.Total.Counts[k]; n == nil || *n != 1 {
			t.Errorf("total row %s = %v, want 1", k, n)
		}
	}
	if t.Failed() {
		t.Logf("interventions: %+v", opsE2EList(t, root, "g1"))
	}
}

func TestOpsDashboardRetryCountsOnce(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	setStatus(t, root, "g1/a", store.TaskBlocked)

	opsE2ERun(t, root, opsCmdEnv(store.OpOriginDashboard), "run", "g1", "--retry-blocked")

	list := opsE2EList(t, root, "g1")
	if len(list) != 1 || list[0].Action != store.OpRetry || list[0].Origin != store.OpOriginDashboard {
		t.Fatalf("interventions = %+v, want one retry from the dashboard", list)
	}
	opsE2EWantCounts(t, root, "g1", map[string]int{store.OpRetry: 1})
}

func TestOpsOriginsToldApart(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)

	opsE2ERun(t, root, opsCmdEnv(""), "review", "changes", "g1/a", "-m", "more")
	opsE2ERun(t, root, opsCmdEnv(store.OpOriginDashboard), "review", "changes", "g1/b", "-m", "more")

	list := opsE2EList(t, root, "g1")
	if len(list) != 2 {
		t.Fatalf("interventions = %+v, want two", list)
	}
	for i, want := range []struct{ task, origin string }{{"g1/a", store.OpOriginCLI}, {"g1/b", store.OpOriginDashboard}} {
		if e := list[i]; e.Action != store.OpSendBack || e.Task != want.task || e.Origin != want.origin {
			t.Errorf("intervention %d = %+v, want send_back of %s from %s", i, e, want.task, want.origin)
		}
	}
	if list[0].Origin == list[1].Origin {
		t.Errorf("cli and dashboard share origin %q", list[0].Origin)
	}
	opsE2EWantCounts(t, root, "g1", map[string]int{store.OpSendBack: 2})
}

func TestOpsAutoWatchAndKeeperSyncsNotCounted(t *testing.T) {
	t.Parallel()
	// g1 and g2 have verified tasks, g3 pending ones; mill itself set them up.
	root := opsCmdSyncRepo(t)
	opsE2ERun(t, root, opsE2EAuto(), "review", "approve", "g1/a")

	// The auto watch of a run running several passes, each a keeper pass with its sync. g3/a
	// is blocked in the store, which records nothing: the run starts no task, it only watches
	// g1 and g2.
	setStatus(t, root, "g3/a", store.TaskBlocked)
	auto := opsE2EAuto()
	auto.RunWatch = true
	passes := 0
	auto.KeepWait = func(context.Context, time.Duration) bool {
		passes++
		return passes < 3
	}
	opsE2ERun(t, root, auto, "run")
	if passes < 3 {
		t.Fatalf("the watch ran %d passes, want 3", passes)
	}
	// A sync by mill itself and the keeper's reconcile from the CLI record nothing either.
	opsE2ERun(t, root, auto, "sync")
	opsE2ERun(t, root, opsCmdEnv(""), "keep")

	for _, g := range []string{"g1", "g2", "g3"} {
		opsE2EWantCounts(t, root, g, nil)
		if list := opsE2EList(t, root, g); len(list) != 0 {
			t.Errorf("goal %s interventions = %+v, want none", g, list)
		}
	}
	if doc := opsE2EStats(t, root); doc.Total.Total != 0 {
		t.Errorf("total = %d, want 0", doc.Total.Total)
	}
}

func TestOpsSignalEndedRunCounted(t *testing.T) {
	t.Parallel()
	root := opsE2ERepo(t)
	opsE2ERun(t, root, opsE2EAuto(), "plan", "approve", "g1")
	opsE2ERun(t, root, opsE2EAuto(), "run", "g1")
	// The added task counts as add_task, whatever the origin.
	opsE2ERun(t, root, opsE2EAuto(), "goal", "add-task", "g1", "--file", addTaskCLIFile(t, "d", `[]`, `["d.txt"]`))

	opsE2ECancelledRun(t, root, "g1/d", "g1")

	list := opsE2EList(t, root, "g1")
	if len(list) != 3 || list[1].Action != store.OpRunStart || list[2].Action != store.OpKilled ||
		list[2].Origin != store.OpOriginCLI {
		t.Fatalf("interventions = %+v, want add_task, then run_start and killed from the cli", list)
	}
	opsE2EWantCounts(t, root, "g1", map[string]int{store.OpAddTask: 1, store.OpRunStart: 1, store.OpKilled: 1})
}

// opsE2EGoldenFields returns the field paths of schema in the golden documents file.
func opsE2EGoldenFields(t *testing.T, schema string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	sc := bufio.NewScanner(bytes.NewReader(jdGoldenBytes))
	for sc.Scan() {
		parts := strings.Fields(sc.Text())
		if len(parts) >= 3 && parts[0] == schema {
			out[parts[1]] = parts[2] == "map"
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatalf("golden documents have no fields of %s", schema)
	}
	return out
}

// opsE2EPaths returns the field paths of the decoded JSON value v at path, named as the golden
// documents name them: a map (golden says "map") has its values at path{}.
func opsE2EPaths(v any, path string, golden map[string]bool, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		for k, e := range x {
			p := path + "." + k
			if golden[path] {
				p = path + "{}"
			}
			out[p] = true
			opsE2EPaths(e, p, golden, out)
		}
	case []any:
		p := path + "[]"
		for _, e := range x {
			out[p] = true
			opsE2EPaths(e, p, golden, out)
		}
	}
}

// opsE2ECheckDoc checks that out is one indented document of schema whose fields are all in
// the golden documents and whose key order is that of doc's type, the golden document type:
// decoding out into doc and encoding it again gives out byte for byte.
func opsE2ECheckDoc(t *testing.T, name, schema, out string, doc any) {
	t.Helper()
	golden := opsE2EGoldenFields(t, schema)
	var raw any
	if err := json.Unmarshal([]byte(out), &raw); err != nil {
		t.Fatalf("%s: %v\n%s", name, err, out)
	}
	paths := map[string]bool{}
	opsE2EPaths(raw, "", golden, paths)
	for p := range paths {
		if _, ok := golden[p]; !ok {
			t.Errorf("%s: field %s is not in the golden %s document", name, p, schema)
		}
	}
	if err := json.Unmarshal([]byte(out), doc); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	var again bytes.Buffer
	if code := encodeJSON(Env{Stdout: &again, Stderr: &again}, name, reflect.ValueOf(doc).Elem().Interface()); code != ExitOK {
		t.Fatalf("%s: re-encode: %s", name, again.String())
	}
	if again.String() != out {
		t.Errorf("%s: key order differs from the golden document:\ngot:\n%s\nwant:\n%s", name, out, again.String())
	}
}

func TestOpsStatsJSONIsStable(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	cli := opsCmdEnv("")
	opsE2ERun(t, root, cli, "review", "changes", "g1/b", "-m", "rename it")
	opsE2ERun(t, root, opsCmdEnv(store.OpOriginDashboard), "review", "reject", "g1/c", "-m", "no")
	setStatus(t, root, "g1/a", store.TaskBlocked)
	opsE2ERun(t, root, cli, "task", "edit", "g1/a", "--file", writeFile(t, editedSpec))

	for _, c := range []struct {
		args   []string
		schema string
		doc    func() any
	}{
		{[]string{"stats", "ops", "--json"}, schemaStatsOps, func() any { return &statsOpsDoc{} }},
		{[]string{"stats", "ops", "--goal", "g1", "--json"}, schemaStatsOps, func() any { return &statsOpsGoalDoc{} }},
		{[]string{"stats", "goals", "--json"}, schemaStatsGoals, func() any { return &statsGoalsDoc{} }},
	} {
		name := strings.Join(c.args, " ")
		first := opsE2ERun(t, root, cli, c.args...).stdout
		second := opsE2ERun(t, root, cli, c.args...).stdout
		if first != second {
			t.Errorf("%s is not byte-identical across runs:\n%s\n---\n%s", name, first, second)
		}
		opsE2ECheckDoc(t, name, c.schema, first, c.doc())
	}
}
