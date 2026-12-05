package graph

import (
	"strings"
	"testing"
)

func mermaid(t *testing.T, g Graph) string {
	t.Helper()
	var b strings.Builder
	if err := Mermaid(&b, g); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func check(t *testing.T, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestMermaidRejectsCycleAndUnknownDependency(t *testing.T) {
	t.Parallel()
	var b strings.Builder
	cycle := Graph{Nodes: []Node{{ID: "a", Label: "a", Status: "pending"}, {ID: "b", Label: "b", Status: "pending"}}, Edges: []Edge{{"a", "b"}, {"b", "a"}}}
	if err := Mermaid(&b, cycle); err == nil || !strings.Contains(err.Error(), "cycle") {
		t.Errorf("cycle: err = %v", err)
	}
	unknown := Graph{Nodes: []Node{{ID: "a", Label: "a", Status: "pending"}}, Edges: []Edge{{"a", "zzz"}}}
	if err := Mermaid(&b, unknown); err == nil || !strings.Contains(err.Error(), "zzz") {
		t.Errorf("unknown: err = %v", err)
	}
	if b.Len() != 0 {
		t.Errorf("wrote output on error: %q", b.String())
	}
}

func TestMermaidFanIn(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: []Node{{ID: "merge-all", Label: "merge-all", Status: "pending"}, {ID: "api.v2", Label: "api.v2", Status: "landed"},
			{ID: "end", Label: "end", Status: "failed"}, {ID: "cli", Label: "cli", Status: "landed"}},
		Edges: []Edge{{"merge-all", "api.v2"}, {"merge-all", "end"}, {"merge-all", "cli"}},
	}
	check(t, mermaid(t, g), `flowchart TD
  api_v2["api.v2<br/>landed"]
  n_end["end<br/>failed"]
  cli["cli<br/>landed"]
  merge_all["merge-all<br/>pending"]
  api_v2 --> merge_all
  n_end --> merge_all
  cli --> merge_all
  classDef landed fill:#2da44e,stroke:#1a7f37,color:#ffffff
  classDef pending fill:#d0d7de,stroke:#8c959f,color:#000000
  classDef failed fill:#cf222e,stroke:#a40e26,color:#ffffff
  class api_v2,cli landed
  class merge_all pending
  class n_end failed
`)
}

func TestMermaidRendersDroppedStatus(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: []Node{{ID: "a", Label: "a", Status: "landed"}, {ID: "b", Label: "b", Status: "dropped"}, {ID: "c", Label: "c", Status: "failed"}},
		Edges: []Edge{{"b", "a"}},
	}
	check(t, mermaid(t, g), `flowchart TD
  a["a<br/>landed"]
  b["b<br/>dropped"]
  c["c<br/>failed"]
  a --> b
  classDef landed fill:#2da44e,stroke:#1a7f37,color:#ffffff
  classDef failed fill:#cf222e,stroke:#a40e26,color:#ffffff
  classDef dropped fill:#ffffff,stroke:#8c959f,color:#57606a,stroke-dasharray:5 5
  class a landed
  class c failed
  class b dropped
`)
}

func TestMarkGivesDroppedItsOwnMark(t *testing.T) {
	t.Parallel()
	if Mark("dropped") == Mark("failed") || Mark("dropped") == "?" {
		t.Errorf("dropped mark = %q, want its own mark", Mark("dropped"))
	}
	if Mark("nonsense") != "?" {
		t.Errorf("unknown status mark = %q, want ?", Mark("nonsense"))
	}
}

func TestCountsListsStatusesInOrder(t *testing.T) {
	t.Parallel()
	g := Graph{Nodes: []Node{{ID: "a", Label: "a", Status: "pending"}, {ID: "b", Label: "b", Status: "zzz"}, {ID: "c", Label: "c", Status: "landed"},
		{ID: "d", Label: "d", Status: "dropped"}, {ID: "e", Label: "e", Status: "pending"}}}
	check(t, Counts(g), "5 tasks: 1 landed, 2 pending, 1 dropped, 1 zzz")
	check(t, Counts(Graph{Nodes: []Node{{ID: "a", Label: "a", Status: "running"}}}), "1 task: 1 running")
	check(t, Counts(Graph{}), "0 tasks")
}
