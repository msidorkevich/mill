package cli

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// needsDraftPlan is goal g2: planned but not approved, so it awaits approval.
const needsDraftPlan = `{
  "goal": "Draft",
  "assumptions": [],
  "tasks": [
    {"id": "x", "title": "X", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["x.txt"], "depends_on": [], "size": "S"}
  ]
}`

// needsPR is the PR URL of g1/b in needsRepo.
const needsPR = "https://github.com/o/r/pull/514"

// needsRepo is goalRepo (the fan-in plan approved as g1, publishing manually) with a draft g2,
// g1/a verified, g1/b published with PR #514 onto the base and g1/c pending. Needing you:
// approve g2's plan, run g1, approve g1/a, review and merge PR #514.
func needsRepo(t *testing.T) string {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), `publish = "manual"`)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, needsDraftPlan)); r.code != ExitOK {
		t.Fatalf("plan g2: %+v", r)
	}
	setStatus(t, root, "g1/a", store.TaskVerified)
	wavesTPublish(t, root, "g1/b", "main", needsPR)
	return root
}

// needsDocument decodes the document of mill needs --json.
type needsDocument struct {
	Schema string       `json:"schema"`
	Items  []needs.Item `json:"items"`
}

func TestNeedsTextListsEachItemOnItsLine(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	lines := strings.Split(strings.TrimRight(r.stdout, "\n"), "\n")
	want := [][]string{
		{"g2", "g2 — approve the plan", "mill plan approve g2"},
		{"g1", "g1 — 1 task waits for a run", "mill run g1"},
		{"g1", "g1/a no PR yet — approve for publishing", "mill review approve g1/a"},
		{"g1", "g1 — no keeper watch: merges and CI are not checked", "mill keep g1 --watch"},
		{"g1", "g1/b #514 — review and merge", "merge #514 on the forge"},
		{needsPR},
	}
	if len(lines) != len(want) {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(want), r.stdout)
	}
	for i, parts := range want {
		for _, p := range parts {
			if !strings.Contains(lines[i], p) {
				t.Errorf("line %d %q lacks %q", i, lines[i], p)
			}
		}
	}
	if r.stderr != "" {
		t.Errorf("stderr = %q, want empty", r.stderr)
	}
}

func TestNeedsJSONDocumentHasSchemaAndSnakeCaseItems(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if doc.Schema != "mill/needs@1" {
		t.Errorf("schema = %q, want mill/needs@1", doc.Schema)
	}
	want := []needs.Item{
		{Kind: needs.KindApprovePlan, GoalID: "g2", Title: "Draft", What: "approve the plan",
			Command: "mill plan approve g2", Key: "A"},
		{Kind: needs.KindRunGoal, GoalID: "g1", Title: "Fan in", What: "1 task waits for a run",
			Command: "mill run g1", Key: "R"},
		{Kind: needs.KindApproveTask, GoalID: "g1", TaskID: "g1/a", Title: "A", What: "approve for publishing",
			Command: "mill review approve g1/a", Key: "a"},
		{Kind: needs.KindNoWatch, GoalID: "g1", Title: "Fan in", What: "no keeper watch: merges and CI are not checked",
			Command: "mill keep g1 --watch", Key: "k"},
		{Kind: needs.KindMerge, GoalID: "g1", TaskID: "g1/b", Title: "B", What: "review and merge", PRNumber: 514, Command: "merge #514 on the forge", Key: "m",
			PRURL: needsPR, CI: needs.CINone, Round: 1, Mergeable: true},
	}
	if !reflect.DeepEqual(doc.Items, want) {
		t.Fatalf("items:\n got %+v\nwant %+v", doc.Items, want)
	}
	// The merge item carries every optional field; its keys are snake_case.
	var raw struct {
		Items []map[string]json.RawMessage `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &raw); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"kind", "goal_id", "task_id", "title", "what", "command", "key", "pr_url", "pr_number", "ci", "round", "mergeable"} {
		if _, ok := raw.Items[4][k]; !ok {
			t.Errorf("merge item lacks key %q: %s", k, r.stdout)
		}
	}
}

func TestNeedsStackedPRListedAsWaiting(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	// g1/c fans in on g1/a (verified, no PR yet) and g1/b (PR #514), stacked on g1/b.
	wavesTPublish(t, root, "g1/c", "review/g1/b", "https://github.com/o/r/pull/515")
	// The merge check needs a real published commit of g1/b, not yet in origin/main.
	gitC(t, root, "update-ref", "refs/remotes/origin/main", "HEAD")
	sha := strings.TrimSpace(gitC(t, root, "commit-tree", "HEAD^{tree}", "-p", "HEAD", "-m", "b"))
	s := openTestStore(t, root)
	if err := s.SaveBranch(context.Background(), store.Branch{TaskID: "g1/b", Name: "mill/g1/b", Base: "main", PublishedRef: "review/g1/b", PublishedSHA: sha}); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.Contains(r.stdout, "g1/b #514 — review and merge") {
		t.Errorf("stdout lacks the mergeable PR #514:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "g1/c #515 — waits for g1/a, #514  ->  merge the PR on the forge first") || strings.Contains(r.stdout, "g1/c #515 — review") {
		t.Errorf("stdout does not list PR #515 as waiting for #514:\n%s", r.stdout)
	}
	j := run(t, root, nil, "needs", "--json")
	var doc needsDocument
	if err := json.Unmarshal([]byte(j.stdout), &doc); err != nil || j.code != ExitOK {
		t.Fatalf("needs --json: %v %+v", err, j)
	}
	found := false
	for _, it := range doc.Items {
		if it.TaskID == "g1/c" {
			found = true
			if it.Mergeable || !reflect.DeepEqual(it.WaitsFor, []string{"g1/a", "g1/b"}) {
				t.Errorf("g1/c item = %+v, want not mergeable, waits_for [g1/a g1/b]", it)
			}
		}
	}
	if !found || !strings.Contains(j.stdout, `"waits_for": [`) {
		t.Errorf("needs --json lacks the waiting g1/c item:\n%s", j.stdout)
	}
	// Merged on the forge (its commit is in the fetched base) but not landed by mill.
	gitC(t, root, "update-ref", "refs/remotes/origin/main", sha)
	r = run(t, root, nil, "needs")
	if !strings.Contains(r.stdout, "g1/c #515 — waits for g1/a, #514 (merged; mill lands it)  ->  merge the PR on the forge first") {
		t.Errorf("stdout does not show #514 as merged:\n%+v", r)
	}
}

func TestNeedsTextShowsTaskDashWhat(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	for _, want := range []string{
		"g1     g1/a no PR yet — approve for publishing  ->  mill review approve g1/a\n",
		"g2     g2 — approve the plan  ->  mill plan approve g2\n",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("stdout lacks %q:\n%s", want, r.stdout)
		}
	}
	// The titles stay in the JSON document only.
	for _, title := range []string{`"A"`, "Draft"} {
		if strings.Contains(r.stdout, title) {
			t.Errorf("stdout shows the title %s:\n%s", title, r.stdout)
		}
	}
}

func TestNeedsEmptyPrintsNothingNeedsYou(t *testing.T) {
	t.Parallel()
	// The tasks of g1 are verified and publish automatically: nothing needs the operator.
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), `publish = "auto"`)
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		setStatus(t, root, id, store.TaskVerified)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || r.stdout != "Nothing needs you.\n" {
		t.Fatalf("needs: %+v", r)
	}
	r = run(t, root, nil, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	if doc.Schema != "mill/needs@1" || doc.Items == nil || len(doc.Items) != 0 {
		t.Fatalf("document = %+v, want schema mill/needs@1 with an empty items array\n%s", doc, r.stdout)
	}
	if !strings.Contains(r.stdout, `"items": []`) {
		t.Errorf("items is not an empty array: %s", r.stdout)
	}
}

func TestNeedsGoalFlagListsOnlyThatGoal(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "--goal", "g1")
	if r.code != ExitOK {
		t.Fatalf("needs --goal g1: %+v", r)
	}
	if strings.Contains(r.stdout, "g2") {
		t.Errorf("needs --goal g1 lists g2:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "mill review approve g1/a") || !strings.Contains(r.stdout, "merge #514 on the forge") {
		t.Errorf("needs --goal g1 lacks g1's items:\n%s", r.stdout)
	}
}

func TestNeedsUnknownGoalHintsGoalList(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "--goal", "g9")
	if r.code != ExitError {
		t.Fatalf("exit = %d, want %d: %+v", r.code, ExitError, r)
	}
	if r.stdout != "" {
		t.Errorf("stdout = %q, want empty", r.stdout)
	}
	if !strings.Contains(r.stderr, "g9") || !strings.Contains(r.stderr, "mill goal list") {
		t.Errorf("stderr = %q, want the goal and a hint to `mill goal list`", r.stderr)
	}
}

func TestNeedsUnexpectedArgsExitUsage(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	r := run(t, root, nil, "needs", "extra")
	if r.code != ExitUsage {
		t.Fatalf("exit = %d, want %d: %+v", r.code, ExitUsage, r)
	}
	if !strings.Contains(r.stderr, "unexpected arguments: extra") {
		t.Errorf("stderr = %q, want the unexpected argument", r.stderr)
	}
}

// holdScopedRunLock takes the run lock of root with scope sc until the test ends, as a live
// `mill run` would.
func holdScopedRunLock(t *testing.T, root string, sc runlock.Scope) {
	t.Helper()
	lock, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, sc)
	if err != nil {
		t.Fatalf("take the run lock: %v", err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Errorf("release the run lock: %v", err)
		}
	})
}

// needsKinds runs mill needs --json in root and returns the kinds of goal goalID's items.
func needsKinds(t *testing.T, root, goalID string) []string {
	t.Helper()
	r := run(t, root, nil, "needs", "--json", "--goal", goalID)
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	kinds := []string{}
	for _, it := range doc.Items {
		kinds = append(kinds, it.Kind)
	}
	return kinds
}

func TestNeedsRunGoalOnlyWithoutALiveRunOnTheGoal(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		scope *runlock.Scope // nil: no run lock held
		want  []string
	}{
		{name: "no run lock", want: []string{needs.KindRunGoal}},
		{name: "run lock for all goals", scope: &runlock.Scope{}, want: []string{needs.KindRunCovers}},
		{name: "run lock for the goal", scope: &runlock.Scope{Goal: "g1"}, want: []string{needs.KindRunCovers}},
		{name: "run lock for one task", scope: &runlock.Scope{Task: "g1/a"}, want: []string{needs.KindRunGoal}},
		{name: "run lock for another goal", scope: &runlock.Scope{Goal: "g7"}, want: []string{needs.KindRunGoal}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
			if tc.scope != nil {
				holdScopedRunLock(t, root, *tc.scope)
			}
			if got := needsKinds(t, root, "g1"); !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("kinds = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNeedsAutoPublishListsNoApproveTaskItems(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"auto", "manual"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), `publish = "`+mode+`"`)
			for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
				setStatus(t, root, id, store.TaskVerified)
			}
			want := []string{}
			if mode == "manual" {
				want = []string{needs.KindApproveTask, needs.KindApproveTask, needs.KindApproveTask}
			}
			if got := needsKinds(t, root, "g1"); !reflect.DeepEqual(got, want) {
				t.Fatalf("publish = %s: kinds = %v, want %v", mode, got, want)
			}
		})
	}
}

func TestNeedsShowsPRNotOpenedForFailedPublishHook(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	appendHookRun(t, root, "g1/b", hook.EventPublish, 1, 10, false, "pushing\nerror: gh auth required\n")
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.Contains(r.stdout, "g1/b — PR not opened: exit 1: error: gh auth required  ->  mill hook run g1/b") {
		t.Errorf("needs lacks the PR not opened item of g1/b:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "review and merge") {
		t.Errorf("needs still lists g1/b to review and merge:\n%s", r.stdout)
	}
	if st := taskStatuses(t, root, "g1/b")["g1/b"]; st != store.TaskPublished {
		t.Errorf("g1/b status = %s, want published", st)
	}
	appendHookRun(t, root, "g1/b", hook.EventPublish, 0, 10, false, "opened "+needsPR+"\n")
	r = run(t, root, nil, "needs")
	if !strings.Contains(r.stdout, "g1/b #514 — review and merge") || strings.Contains(r.stdout, "PR not opened") {
		t.Errorf("after a successful re-run needs = \n%s\nwant g1/b back to review and merge", r.stdout)
	}
}
