package graph

import (
	"slices"
	"strings"
)

// Row is one line of the task tree (UI5): a task, where it sits and what it waits for. It
// holds data only; rendering is up to the caller.
type Row struct {
	ID        string
	Label     string
	Status    string
	Phase     string   // what a running task is doing; "" when not known
	PR        string   // the task's PR number as text; "" when none (see Node.PR)
	Depth     int      // 0 for roots
	Prefix    string   // continuation art of the ancestors: "│  " or three spaces per level
	Connector string   // "" for roots, "├─ "/"└─ " for children, "├─▶ "/"└─▶ " for joins
	Joins     []string // labels of the siblings a join gathers, in plan order; nil otherwise
	WaitsFor  []string // labels of extra dependencies not yet verified, in plan order; nil otherwise
}

// Finished reports whether a task with status is done for good: landed or dropped.
func Finished(status string) bool {
	return status == "landed" || status == "dropped"
}

// waitDone reports whether a task with status needs no waiting for: verified, published,
// mergeable, ci-green, ci-red, landed or dropped. A task waiting on one of these is not listed in WaitsFor.
func waitDone(status string) bool {
	return status == "verified" || status == "published" || status == "mergeable" || status == "ci-green" || status == "ci-red" || Finished(status)
}

// Tree returns the rows of g's task tree in display order. Edges implied by a longer path
// are dropped; each task hangs under its primary parent, the reduced dependency with the
// longest chain from a root (ties: plan order). A task whose reduced dependencies are all
// children of one task is a join, drawn under that task right after those siblings. Any
// other reduced dependency not yet verified (see waitDone) is listed in the row's WaitsFor.
// A pending task whose primary parent is finished while another reduced dependency is not
// hangs under that live blocker instead (see lwLiveParent).
func Tree(g Graph) ([]Row, error) {
	order, _, err := g.order()
	if err != nil {
		return nil, err
	}
	index := map[string]int{}
	for i, n := range g.Nodes {
		index[n.ID] = i
	}
	// deps[i]: node indexes i depends on, de-duplicated, in plan order.
	deps := make([][]int, len(g.Nodes))
	for _, e := range g.Edges {
		from, to := index[e.From], index[e.To]
		if !slices.Contains(deps[from], to) {
			deps[from] = append(deps[from], to)
		}
	}
	for i := range deps {
		slices.Sort(deps[i])
	}
	// reach[i]: every node i depends on, directly or not.
	reach := make([]map[int]bool, len(g.Nodes))
	for _, i := range order {
		reach[i] = map[int]bool{}
		for _, d := range deps[i] {
			reach[i][d] = true
			for r := range reach[d] {
				reach[i][r] = true
			}
		}
	}
	// reduced[i]: deps of i not reachable through another dep.
	reduced := make([][]int, len(g.Nodes))
	for i := range deps {
		for _, to := range deps[i] {
			implied := false
			for _, d := range deps[i] {
				if d != to && reach[d][to] {
					implied = true
					break
				}
			}
			if !implied {
				reduced[i] = append(reduced[i], to)
			}
		}
	}
	depth := make([]int, len(g.Nodes))
	primary := make([]int, len(g.Nodes))
	for _, i := range order {
		primary[i] = -1
		for _, d := range reduced[i] {
			if primary[i] < 0 || depth[d] > depth[primary[i]] {
				primary[i] = d
			}
		}
		if primary[i] >= 0 {
			depth[i] = depth[primary[i]] + 1
		}
	}
	// parent[i]: the node i is drawn under (-1 for roots); join[i]: i is drawn as a join.
	parent := make([]int, len(g.Nodes))
	join := make([]bool, len(g.Nodes))
	for _, i := range order {
		parent[i] = primary[i]
		if live := lwLiveParent(g, i, primary[i], reduced[i], depth); live >= 0 {
			parent[i] = live
			continue
		}
		if len(reduced[i]) < 2 {
			continue
		}
		p := primary[reduced[i][0]]
		shared := p >= 0
		for _, d := range reduced[i][1:] {
			if primary[d] != p {
				shared = false
				break
			}
		}
		if shared {
			parent[i], join[i] = p, true
		}
	}
	children := make([][]int, len(g.Nodes))
	var roots []int
	for i := range g.Nodes {
		switch {
		case parent[i] < 0:
			roots = append(roots, i)
		case !join[i]:
			children[parent[i]] = append(children[parent[i]], i)
		}
	}
	// Joins go right after the last of their siblings, in plan order among joins that
	// follow the same sibling. A join's siblings are ordinary children (their primary parent
	// is the join's parent), so they are all placed already.
	for i := range g.Nodes {
		if !join[i] {
			continue
		}
		kids := children[parent[i]]
		at := 0
		for k, c := range kids {
			if slices.Contains(reduced[i], c) {
				at = k + 1
			}
		}
		for at < len(kids) && join[kids[at]] {
			at++
		}
		children[parent[i]] = slices.Insert(kids, at, i)
	}
	labels := func(ids []int) []string {
		var out []string
		for _, d := range ids {
			out = append(out, g.Nodes[d].Label)
		}
		return out
	}
	var rows []Row
	var walk func(i, depth int, prefix, connector string)
	walk = func(i, depth int, prefix, connector string) {
		n := g.Nodes[i]
		row := Row{ID: n.ID, Label: n.Label, Status: n.Status, Phase: n.Phase, PR: n.PR, Depth: depth, Prefix: prefix, Connector: connector}
		if join[i] {
			row.Joins = labels(reduced[i])
		} else {
			var waits []int
			for _, d := range reduced[i] {
				if d != parent[i] && !waitDone(g.Nodes[d].Status) {
					waits = append(waits, d)
				}
			}
			row.WaitsFor = labels(waits)
		}
		rows = append(rows, row)
		childPrefix := ""
		if depth > 0 {
			childPrefix = prefix + "│  "
			if strings.HasPrefix(connector, "└") {
				childPrefix = prefix + "   "
			}
		}
		for k, c := range children[i] {
			last := k == len(children[i])-1
			conn := "├─ "
			if last {
				conn = "└─ "
			}
			if join[c] {
				conn = conn[:len(conn)-1] + "▶ "
			}
			walk(c, depth+1, childPrefix, conn)
		}
	}
	for _, r := range roots {
		walk(r, 0, "", "")
	}
	return rows, nil
}

// lwLiveParent returns the node pending task i is drawn under when its primary parent is
// finished but another of its reduced dependencies is not: the deepest unfinished one
// (ties: plan order). It returns -1 when i is not pending, has no primary parent, or its
// dependencies are all finished or all unfinished; i then keeps its static placement.
func lwLiveParent(g Graph, i, primary int, reduced []int, depth []int) int {
	if g.Nodes[i].Status != "pending" || primary < 0 || !Finished(g.Nodes[primary].Status) {
		return -1
	}
	live := -1
	for _, d := range reduced {
		if Finished(g.Nodes[d].Status) {
			continue
		}
		if live < 0 || depth[d] > depth[live] {
			live = d
		}
	}
	return live
}
