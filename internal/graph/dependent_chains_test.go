package graph

import (
	"strings"
	"testing"
)

func noneDone(string) bool { return false }

func TestDependentChainsCountsLinearChain(t *testing.T) {
	t.Parallel()
	// c depends on b, b depends on a: a<-b<-c.
	g := Graph{
		Nodes: []Node{{ID: "a"}, {ID: "b"}, {ID: "c"}},
		Edges: []Edge{{"b", "a"}, {"c", "b"}},
	}
	got, err := DependentChains(g, noneDone)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"a": 3, "b": 2, "c": 1}
	for id, n := range want {
		if got[id] != n {
			t.Errorf("DependentChains[%s] = %d, want %d", id, got[id], n)
		}
	}
}

func TestDependentChainsTakesLongerBranchOfDiamond(t *testing.T) {
	t.Parallel()
	// d depends on b and c; b depends on a; c depends on x, which depends on a.
	// The branch through b and c and x is the longer one for a.
	g := Graph{
		Nodes: []Node{{ID: "a"}, {ID: "b"}, {ID: "c"}, {ID: "d"}, {ID: "x"}},
		Edges: []Edge{{"b", "a"}, {"c", "x"}, {"x", "a"}, {"d", "b"}, {"d", "c"}},
	}
	got, err := DependentChains(g, noneDone)
	if err != nil {
		t.Fatal(err)
	}
	// a -> x -> c -> d is 4 nodes; a -> b -> d is 3.
	if got["a"] != 4 {
		t.Errorf("DependentChains[a] = %d, want 4 (the longer branch)", got["a"])
	}
	if got["d"] != 1 || got["b"] != 2 || got["x"] != 3 || got["c"] != 2 {
		t.Errorf("DependentChains = %v, want d=1 b=2 x=3 c=2", got)
	}
}

func TestDependentChainsCountsDoneNodesAsZero(t *testing.T) {
	t.Parallel()
	// a<-b<-c with b done: b counts 0, c counts 1 from its own start, and a stops at b.
	g := Graph{
		Nodes: []Node{{ID: "a"}, {ID: "b"}, {ID: "c"}},
		Edges: []Edge{{"b", "a"}, {"c", "b"}},
	}
	done := func(id string) bool { return id == "b" }
	got, err := DependentChains(g, done)
	if err != nil {
		t.Fatal(err)
	}
	if got["b"] != 0 {
		t.Errorf("DependentChains[b] = %d, want 0 for a done node", got["b"])
	}
	if got["c"] != 1 {
		t.Errorf("DependentChains[c] = %d, want 1 (its own start, not extended through done b)", got["c"])
	}
	if got["a"] != 1 {
		t.Errorf("DependentChains[a] = %d, want 1 (chain stops at done b)", got["a"])
	}
}

func TestDependentChainsReportsCycleByNode(t *testing.T) {
	t.Parallel()
	// b and c depend on each other; a depends on b.
	g := Graph{
		Nodes: []Node{{ID: "a"}, {ID: "b"}, {ID: "c"}},
		Edges: []Edge{{"a", "b"}, {"b", "c"}, {"c", "b"}},
	}
	_, err := DependentChains(g, noneDone)
	if err == nil {
		t.Fatal("DependentChains on a cycle returned no error")
	}
	if !strings.Contains(err.Error(), `"b"`) && !strings.Contains(err.Error(), `"c"`) {
		t.Errorf("error %q does not name a node on the cycle (b or c)", err)
	}
}
