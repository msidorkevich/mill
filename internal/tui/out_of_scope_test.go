package tui

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestNeedsPaneShowsOutOfScopeFindings(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := movStore(t)
	// g2/c passed with only a finding about a.txt, which g1/a (published, not landed) owns.
	if _, err := s.AppendEvent(ctx, "task-verdict", "g2", "g2/c", map[string]any{"attempt": 1, "head": "abc",
		"verdict": map[string]any{"verdict": "fail"}}); err != nil {
		t.Fatal(err)
	}
	findings := []prompt.Finding{{Source: "verifier", File: "a.txt", Issue: "bad"}}
	if _, err := s.AppendEvent(ctx, "verifier-out-of-scope", "g2", "g2/c", map[string]any{"attempt": 1,
		"findings": findings, "owners": map[string][]string{"a.txt": {"g1/a"}}}); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, s, "g2/c", store.TaskVerified)
	items, err := needs.Compute(ctx, s, needs.Options{Base: "main", AutoPublish: true})
	if err != nil {
		t.Fatalf("needs.Compute: %v", err)
	}
	m := movModel(t, s, items)
	v := screen(m)
	if !strings.Contains(v, "g2/c no PR yet — verifier-out-of-scope: [verifier] a.txt: bad (owned by g1/a)") {
		t.Errorf("Needs you lacks the out-of-scope finding of g2/c:\n%s", v)
	}
}
