package cli

import (
	"encoding/json"
	"os"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
)

// needsAllRepo initializes a repository against the shared store at shared and plans one draft
// goal in it (an approve-plan item).
func needsAllRepo(t *testing.T, shared string) string {
	t.Helper()
	root := sharedStoreInit(t, shared)
	if r := runEnv(t, root, Env{StorePath: shared}, "plan", "--file", writePlan(t, needsDraftPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	return root
}

// needsAllJSON runs mill needs with args in dir and decodes its JSON document.
func needsAllJSON(t *testing.T, dir, shared string, args ...string) (needsDocument, result) {
	t.Helper()
	r := runEnv(t, dir, Env{StorePath: shared}, append([]string{"needs", "--json"}, args...)...)
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, r.stdout)
	}
	return doc, r
}

// needsAllKeys reduces items to "repo goal kind" strings.
func needsAllKeys(doc needsDocument) []string {
	out := []string{}
	for _, it := range doc.Items {
		out = append(out, it.Repo+" "+it.GoalID+" "+it.Kind)
	}
	return out
}

func TestNeedsAllListsEveryRepositoryTaggedWithItsRoot(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	a := needsAllRepo(t, shared) // g1
	b := needsAllRepo(t, shared) // g2

	doc, r := needsAllJSON(t, a, shared, "--all")
	want := []string{a + " g1 approve-plan", b + " g2 approve-plan"}
	if a > b {
		want[0], want[1] = want[1], want[0]
	}
	if got := needsAllKeys(doc); !reflect.DeepEqual(got, want) {
		t.Errorf("items = %q, want %q", got, want)
	}
	if r.stderr != "" {
		t.Errorf("stderr = %q, want empty", r.stderr)
	}

	tr := runEnv(t, b, Env{StorePath: shared}, "needs", "--all")
	if tr.code != ExitOK {
		t.Fatalf("needs --all: %+v", tr)
	}
	for _, root := range []string{a, b} {
		if !strings.Contains(tr.stdout, "Repository "+root+"\n") {
			t.Errorf("text output lacks the header of %s:\n%s", root, tr.stdout)
		}
	}
	lines := strings.Split(strings.TrimRight(tr.stdout, "\n"), "\n")
	if len(lines) != 5 || lines[2] != "" {
		t.Fatalf("text output is not two groups of header and item:\n%s", tr.stdout)
	}
	for _, i := range []int{1, 4} {
		if !strings.Contains(lines[i], "approve the plan") {
			t.Errorf("line %d %q is not an approve-plan item", i, lines[i])
		}
	}
}

func TestNeedsAllWithoutFlagListsOnlyCurrentRepository(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	a := needsAllRepo(t, shared) // g1
	needsAllRepo(t, shared)      // g2

	doc, _ := needsAllJSON(t, a, shared)
	if got, want := needsAllKeys(doc), []string{" g1 approve-plan"}; !reflect.DeepEqual(got, want) {
		t.Errorf("items = %q, want %q (no repo tag, only this repository)", got, want)
	}
	r := runEnv(t, a, Env{StorePath: shared}, "needs")
	if r.code != ExitOK || strings.Contains(r.stdout, "g2") || strings.Contains(r.stdout, "Repository ") {
		t.Errorf("needs = %+v, want only g1 without a repository header", r)
	}
}

func TestNeedsAllReportsAndSkipsMissingRepository(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	a := needsAllRepo(t, shared) // g1
	gone := needsAllRepo(t, shared)
	if err := os.RemoveAll(gone); err != nil {
		t.Fatal(err)
	}

	doc, r := needsAllJSON(t, a, shared, "--all")
	if got, want := needsAllKeys(doc), []string{a + " g1 approve-plan"}; !reflect.DeepEqual(got, want) {
		t.Errorf("items = %q, want %q", got, want)
	}
	lines := strings.Split(strings.TrimRight(r.stderr, "\n"), "\n")
	if len(lines) != 1 || !strings.Contains(lines[0], "skipped repository "+gone) {
		t.Errorf("stderr = %q, want one warning naming %s", r.stderr, gone)
	}
}

func TestNeedsAllMissingConfigIsNotNothingToDo(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	a := needsAllRepo(t, shared)
	if err := os.Remove(project.PathsAt(a).Config); err != nil {
		t.Fatal(err)
	}
	other := sharedStoreInit(t, shared)

	r := runEnv(t, other, Env{StorePath: shared}, "needs", "--all")
	if r.code != ExitOK {
		t.Fatalf("needs --all: %+v", r)
	}
	if strings.Contains(r.stdout, "Nothing needs you.") {
		t.Errorf("stdout claims nothing to do with a skipped repository:\n%s", r.stdout)
	}
	if !strings.Contains(r.stdout, "1 skipped") {
		t.Errorf("stdout does not count the skipped repository:\n%s", r.stdout)
	}
	if n := strings.Count(r.stderr, "skipped repository "+a); n != 1 {
		t.Errorf("stderr = %q, want one warning naming %s", r.stderr, a)
	}
}
