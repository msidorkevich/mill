package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/prompt"
)

// oosNeedsRepo is needsRepo with g1/a verified after a verification whose only finding was
// about c.txt, a file g1/c owns.
func oosNeedsRepo(t *testing.T) string {
	t.Helper()
	root := needsRepo(t)
	s := openTestStore(t, root)
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, "task-verdict", "g1", "g1/a", map[string]any{"attempt": 1, "head": "abc",
		"verdict": map[string]any{"verdict": "fail"}}); err != nil {
		t.Fatal(err)
	}
	findings := []prompt.Finding{{Source: "verifier", File: "c.txt", Line: 2, Issue: "c is wrong"}}
	if _, err := s.AppendEvent(ctx, "verifier-out-of-scope", "g1", "g1/a", map[string]any{"attempt": 1,
		"findings": findings, "owners": map[string][]string{"c.txt": {"g1/c"}}}); err != nil {
		t.Fatal(err)
	}
	return root
}

const oosNeedsLine = "verifier-out-of-scope: [verifier] c.txt:2: c is wrong (owned by g1/c)"

func TestNeedsListsOutOfScopeFindingsOfVerifiedTask(t *testing.T) {
	t.Parallel()
	root := oosNeedsRepo(t)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	found := false
	for _, l := range strings.Split(r.stdout, "\n") {
		if strings.Contains(l, "g1/a no PR yet — "+oosNeedsLine) {
			found = true
			if !strings.Contains(l, "mill review show g1/a") || !strings.Contains(l, "mill review approve g1/a") {
				t.Errorf("out-of-scope line lacks the review commands: %q", l)
			}
		}
	}
	if !found {
		t.Fatalf("needs lacks the out-of-scope finding of g1/a:\n%s", r.stdout)
	}

	r = run(t, root, nil, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("decode: %v\n%s", err, r.stdout)
	}
	n := 0
	for _, it := range doc.Items {
		if it.Kind == needs.KindOutOfScope && it.TaskID == "g1/a" && it.What == oosNeedsLine {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("needs --json has %d out-of-scope items for g1/a, want 1:\n%s", n, r.stdout)
	}
	if !strings.Contains(r.stdout, `"kind": "out-of-scope"`) && !strings.Contains(r.stdout, `"kind":"out-of-scope"`) {
		t.Errorf("needs --json lacks kind out-of-scope:\n%s", r.stdout)
	}
}

func TestNeedsDropsOutOfScopeFindingsOnceTheTaskIsApproved(t *testing.T) {
	t.Parallel()
	root := oosNeedsRepo(t)
	if err := openTestStore(t, root).ApproveTask(context.Background(), "g1/a", 1); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || strings.Contains(r.stdout, "verifier-out-of-scope") {
		t.Fatalf("needs after approval still lists the out-of-scope finding: %+v", r)
	}
}
