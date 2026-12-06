package graph

import (
	"fmt"
	"strings"
	"testing"
)

// treeNodes builds nodes whose label is their id, all with status.
func treeNodes(status string, ids ...string) []Node {
	var out []Node
	for _, id := range ids {
		out = append(out, Node{ID: id, Label: id, Status: status})
	}
	return out
}

// treeLines shows rows as one line each: prefix, connector, label, then joins and waits.
func treeLines(rows []Row) string {
	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%d|%s%s%s %s", r.Depth, r.Prefix, r.Connector, r.Label, r.Status)
		if r.Joins != nil {
			fmt.Fprintf(&b, " joins %s", strings.Join(r.Joins, ","))
		}
		if r.WaitsFor != nil {
			fmt.Fprintf(&b, " waits %s", strings.Join(r.WaitsFor, ","))
		}
		b.WriteString("\n")
	}
	return b.String()
}

func treeCheck(t *testing.T, g Graph, want string) {
	t.Helper()
	rows, err := Tree(g)
	if err != nil {
		t.Fatal(err)
	}
	if got := treeLines(rows); got != want {
		t.Errorf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestTreeDropsEdgeImpliedByLongerPath(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: treeNodes("pending", "a", "b", "c"),
		Edges: []Edge{{"c", "a"}, {"b", "a"}, {"c", "b"}},
	}
	treeCheck(t, g, `0|a pending
1|└─ b pending
2|   └─ c pending
`)
}

func TestTreeChain(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: []Node{{ID: "c", Label: "c", Status: "pending"}, {ID: "b", Label: "b", Status: "running"}, {ID: "a", Label: "a", Status: "landed"}},
		Edges: []Edge{{"c", "b"}, {"b", "a"}},
	}
	treeCheck(t, g, `0|a landed
1|└─ b running
2|   └─ c pending
`)
}

func TestTreePrimaryParentIsDeepestDependency(t *testing.T) {
	t.Parallel()
	// e depends on b (depth 1) and d (depth 2): it hangs under d, the longer chain.
	g := Graph{
		Nodes: treeNodes("pending", "a", "b", "c", "d", "e"),
		Edges: []Edge{{"b", "a"}, {"c", "a"}, {"d", "c"}, {"e", "b"}, {"e", "d"}},
	}
	treeCheck(t, g, `0|a pending
1|├─ b pending
1|└─ c pending
2|   └─ d pending
3|      └─ e pending waits b
`)
}

func TestTreePrimaryParentTieGoesToPlanOrder(t *testing.T) {
	t.Parallel()
	// d depends on c and b, both at depth 1 under different roots: b comes first in plan order.
	g := Graph{
		Nodes: treeNodes("pending", "x", "y", "b", "c", "d"),
		Edges: []Edge{{"b", "x"}, {"c", "y"}, {"d", "c"}, {"d", "b"}},
	}
	treeCheck(t, g, `0|x pending
1|└─ b pending
2|   └─ d pending waits c
0|y pending
1|└─ c pending
`)
}

func TestTreeJoinFollowsItsSiblings(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: treeNodes("pending", "a", "b", "c", "e", "d", "f"),
		Edges: []Edge{{"b", "a"}, {"c", "a"}, {"e", "a"}, {"d", "b"}, {"d", "c"}, {"f", "d"}},
	}
	treeCheck(t, g, `0|a pending
1|├─ b pending
1|├─ c pending
1|├─▶ d pending joins b,c
2|│  └─ f pending
1|└─ e pending
`)
	rows, err := Tree(g)
	if err != nil {
		t.Fatal(err)
	}
	if rows[3].WaitsFor != nil {
		t.Errorf("join waits for %v, want nil", rows[3].WaitsFor)
	}
}

func TestTreeLastJoinGetsCornerConnector(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: treeNodes("pending", "a", "b", "c", "d"),
		Edges: []Edge{{"b", "a"}, {"c", "a"}, {"d", "b"}, {"d", "c"}},
	}
	treeCheck(t, g, `0|a pending
1|├─ b pending
1|├─ c pending
1|└─▶ d pending joins b,c
`)
}

func TestTreeDiamondUnderRootIsJoin(t *testing.T) {
	t.Parallel()
	// A diamond whose top is not a root: the join sits under the fan-out task.
	g := Graph{
		Nodes: treeNodes("landed", "r", "a", "b", "c", "d"),
		Edges: []Edge{{"a", "r"}, {"b", "a"}, {"c", "a"}, {"d", "b"}, {"d", "c"}},
	}
	treeCheck(t, g, `0|r landed
1|└─ a landed
2|   ├─ b landed
2|   ├─ c landed
2|   └─▶ d landed joins b,c
`)
}

func TestTreeWaitsForOnlyUnfinishedDependencies(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		want   string
	}{
		{"pending", " waits x"},
		{"failed", " waits x"},
		{"landed", ""},
		{"dropped", ""},
	} {
		g := Graph{
			Nodes: []Node{{ID: "a", Label: "a", Status: "landed"}, {ID: "b", Label: "b", Status: "running"}, {ID: "x", Label: "x", Status: tc.status}, {ID: "c", Label: "c", Status: "pending"}},
			Edges: []Edge{{"b", "a"}, {"c", "b"}, {"c", "x"}},
		}
		treeCheck(t, g, `0|a landed
1|└─ b running
2|   └─ c pending`+tc.want+`
0|x `+tc.status+`
`)
	}
}

func TestTreeWaitsForHidesVerifiedPublishedAndLandedDependencies(t *testing.T) {
	t.Parallel()
	// c hangs under b; the other dependencies are roots, so each is an extra wait of c.
	g := Graph{
		Nodes: []Node{
			{ID: "a", Label: "a", Status: "landed"}, {ID: "b", Label: "b", Status: "running"}, {ID: "c", Label: "c", Status: "pending"},
			{ID: "vf", Label: "vf", Status: "verified"}, {ID: "pb", Label: "pb", Status: "published"}, {ID: "ld", Label: "ld", Status: "landed"}, {ID: "dr", Label: "dr", Status: "dropped"},
			{ID: "pe", Label: "pe", Status: "pending"}, {ID: "ru", Label: "ru", Status: "running"}, {ID: "bl", Label: "bl", Status: "blocked"}, {ID: "fa", Label: "fa", Status: "failed"},
		},
		Edges: []Edge{
			{"b", "a"}, {"c", "b"},
			{"c", "vf"}, {"c", "pb"}, {"c", "ld"}, {"c", "dr"},
			{"c", "pe"}, {"c", "ru"}, {"c", "bl"}, {"c", "fa"},
		},
	}
	treeCheck(t, g, `0|a landed
1|└─ b running
2|   └─ c pending waits pe,ru,bl,fa
0|vf verified
0|pb published
0|ld landed
0|dr dropped
0|pe pending
0|ru running
0|bl blocked
0|fa failed
`)
}

func TestTreeG55Shape(t *testing.T) {
	t.Parallel()
	nodes := func(rebase string) []Node {
		return []Node{
			{ID: "restack-engine", Label: "restack-engine", Status: "landed"},
			{ID: "sync-uses-engine", Label: "sync-uses-engine", Status: "landed"},
			{ID: "keep-uses-engine", Label: "keep-uses-engine", Status: "landed"},
			{ID: "rebase-reprepare-resolve", Label: "rebase-reprepare-resolve", Status: rebase},
			{ID: "restack-resolve-e2e", Label: "restack-resolve-e2e", Status: "pending"},
			{ID: "readme-resolve-path", Label: "readme-resolve-path", Status: "pending"},
		}
	}
	edges := []Edge{
		{"sync-uses-engine", "restack-engine"},
		{"keep-uses-engine", "sync-uses-engine"},
		{"rebase-reprepare-resolve", "restack-engine"},
		{"restack-resolve-e2e", "keep-uses-engine"},
		{"restack-resolve-e2e", "rebase-reprepare-resolve"},
		{"restack-resolve-e2e", "restack-engine"},
		{"readme-resolve-path", "keep-uses-engine"},
		{"readme-resolve-path", "rebase-reprepare-resolve"},
	}
	treeCheck(t, Graph{Nodes: nodes("blocked"), Edges: edges}, `0|restack-engine landed
1|├─ sync-uses-engine landed
2|│  └─ keep-uses-engine landed
1|└─ rebase-reprepare-resolve blocked
2|   ├─ restack-resolve-e2e pending
2|   └─ readme-resolve-path pending
`)
	treeCheck(t, Graph{Nodes: nodes("landed"), Edges: edges}, `0|restack-engine landed
1|├─ sync-uses-engine landed
2|│  └─ keep-uses-engine landed
3|│     ├─ restack-resolve-e2e pending
3|│     └─ readme-resolve-path pending
1|└─ rebase-reprepare-resolve landed
`)
}

func TestTreePlacesPendingUnderUnfinishedDependency(t *testing.T) {
	t.Parallel()
	// c's static parent is b (the longest chain); x and y are its other dependencies.
	g := func(b, x, y string) Graph {
		return Graph{
			Nodes: []Node{
				{ID: "a", Label: "a", Status: "landed"}, {ID: "b", Label: "b", Status: b},
				{ID: "x", Label: "x", Status: x}, {ID: "w", Label: "w", Status: "landed"}, {ID: "y", Label: "y", Status: y},
				{ID: "c", Label: "c", Status: "pending"},
			},
			Edges: []Edge{{"b", "a"}, {"y", "w"}, {"c", "b"}, {"c", "x"}, {"c", "y"}},
		}
	}
	// b landed, x running: c moves under x.
	treeCheck(t, g("landed", "running", "landed"), `0|a landed
1|└─ b landed
0|x running
1|└─ c pending
0|w landed
1|└─ y landed
`)
	// b landed, x and y unfinished: c goes under the deeper y and still waits for x.
	treeCheck(t, g("landed", "running", "pending"), `0|a landed
1|└─ b landed
0|x running
0|w landed
1|└─ y pending
2|   └─ c pending waits x
`)
	// All dependencies unfinished (a fresh plan): static placement.
	treeCheck(t, g("pending", "pending", "pending"), `0|a landed
1|└─ b pending
2|   └─ c pending waits x,y
0|x pending
0|w landed
1|└─ y pending
`)
	// All dependencies finished: static placement.
	treeCheck(t, g("landed", "landed", "landed"), `0|a landed
1|└─ b landed
2|   └─ c pending
0|x landed
0|w landed
1|└─ y landed
`)
}

func TestTreeRejectsCycleAndUnknownNode(t *testing.T) {
	t.Parallel()
	cycle := Graph{Nodes: treeNodes("pending", "a", "b"), Edges: []Edge{{"a", "b"}, {"b", "a"}}}
	if rows, err := Tree(cycle); err == nil || !strings.Contains(err.Error(), "cycle") || rows != nil {
		t.Errorf("cycle: rows = %v, err = %v", rows, err)
	}
	unknown := Graph{Nodes: treeNodes("pending", "a"), Edges: []Edge{{"a", "zzz"}}}
	if rows, err := Tree(unknown); err == nil || !strings.Contains(err.Error(), "zzz") || rows != nil {
		t.Errorf("unknown: rows = %v, err = %v", rows, err)
	}
	dup := Graph{Nodes: treeNodes("pending", "a", "a")}
	if _, err := Tree(dup); err == nil || !strings.Contains(err.Error(), "twice") {
		t.Errorf("duplicate: err = %v", err)
	}
}

func TestTreeFinishedMeansLandedOrDropped(t *testing.T) {
	t.Parallel()
	for _, s := range statusOrder {
		if got, want := Finished(s), s == "landed" || s == "dropped"; got != want {
			t.Errorf("Finished(%q) = %v, want %v", s, got, want)
		}
	}
}

func TestTreeCopiesPhase(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: []Node{{ID: "a", Label: "a", Status: "landed"}, {ID: "b", Label: "b", Status: "running", Phase: "gate"}},
		Edges: []Edge{{"b", "a"}},
	}
	rows, err := Tree(g)
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 2 || rows[0].Phase != "" || rows[1].Phase != "gate" {
		t.Errorf("rows = %+v, want phase gate on b only", rows)
	}
}
