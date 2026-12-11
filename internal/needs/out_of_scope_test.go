package needs

import (
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

// oosFixture is goal g1 with tasks a, b and c where a passed verification with only findings
// about b.txt (owned by b) and c.txt (owned by b and c), recorded as the pipeline records them.
func oosFixture(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c"})
	f.status("g1/a", store.TaskRunning)
	if _, err := f.s.AppendEvent(f.ctx, "task-verdict", "g1", "g1/a", map[string]any{"attempt": 1, "head": "abc",
		"verdict": map[string]any{"verdict": "fail"}}); err != nil {
		t.Fatal(err)
	}
	findings := []prompt.Finding{
		{Source: "verifier", File: "b.txt", Line: 3, Issue: "b is wrong"},
		{Source: "verifier", File: "c.txt", Issue: "c is wrong"},
	}
	owners := map[string][]string{"b.txt": {"g1/b"}, "c.txt": {"g1/b", "g1/c"}}
	if _, err := f.s.AppendEvent(f.ctx, "verifier-out-of-scope", "g1", "g1/a",
		map[string]any{"attempt": 1, "findings": findings, "owners": owners}); err != nil {
		t.Fatal(err)
	}
	f.status("g1/a", store.TaskVerified)
	return f
}

func oosItems(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == KindOutOfScope {
			out = append(out, it)
		}
	}
	return out
}

func TestVerifiedTaskWithOnlyOutOfScopeFindingsIsListed(t *testing.T) {
	t.Parallel()
	f := oosFixture(t)
	cmd := "mill review show g1/a, then mill review approve g1/a"
	want := []Item{
		{Kind: KindOutOfScope, GoalID: "g1", TaskID: "g1/a", Title: "Task a", NoPR: true, Key: "a", Command: cmd,
			What: "verifier-out-of-scope: [verifier] b.txt:3: b is wrong (owned by g1/b)"},
		{Kind: KindOutOfScope, GoalID: "g1", TaskID: "g1/a", Title: "Task a", NoPR: true, Key: "a", Command: cmd,
			What: "verifier-out-of-scope: [verifier] c.txt: c is wrong (owned by g1/b, g1/c)"},
	}
	if got := oosItems(f.compute()); !reflect.DeepEqual(got, want) {
		t.Fatalf("out-of-scope items = %+v\nwant %+v", got, want)
	}
	tk, err := f.s.GetTask(f.ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified {
		t.Errorf("g1/a is %s, want verified: out-of-scope findings must not block it", tk.Status)
	}
}

func TestOutOfScopeItemGoesAwayWhenTheTaskIsApproved(t *testing.T) {
	t.Parallel()
	f := oosFixture(t)
	if err := f.s.ApproveTask(f.ctx, "g1/a", 1); err != nil {
		t.Fatal(err)
	}
	if got := oosItems(f.compute()); len(got) != 0 {
		t.Fatalf("approved task still has out-of-scope items: %+v", got)
	}
}

func TestOutOfScopeItemGoesAwayWhenEveryOwnerLands(t *testing.T) {
	t.Parallel()
	f := oosFixture(t)
	f.status("g1/b", store.TaskLanded)
	got := oosItems(f.compute())
	if len(got) != 1 || got[0].What != "verifier-out-of-scope: [verifier] c.txt: c is wrong (owned by g1/b, g1/c)" {
		t.Fatalf("with g1/b landed, out-of-scope items = %+v, want only the c.txt finding (g1/c is open)", got)
	}
	f.status("g1/c", store.TaskLanded)
	if got := oosItems(f.compute()); len(got) != 0 {
		t.Fatalf("every owner landed but out-of-scope items remain: %+v", got)
	}
}

func TestOutOfScopeItemOnlyForTheLatestVerification(t *testing.T) {
	t.Parallel()
	f := oosFixture(t)
	f.status("g1/a", store.TaskRunning)
	if _, err := f.s.AppendEvent(f.ctx, "task-verdict", "g1", "g1/a", map[string]any{"attempt": 2, "head": "def",
		"verdict": map[string]any{"verdict": "pass"}}); err != nil {
		t.Fatal(err)
	}
	f.status("g1/a", store.TaskVerified)
	if got := oosItems(f.compute()); len(got) != 0 {
		t.Fatalf("a later clean verification still lists out-of-scope items: %+v", got)
	}
}
