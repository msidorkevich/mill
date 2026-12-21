package graph

import "fmt"

// LongestChain returns the dependency chain of g with the greatest total weight, its ids in
// order (each node depends on the one before it), and that total. weight gives each node's
// weight by id. Ties go to the chain that ends, and then runs through, nodes earlier in
// dependency order. It returns no ids for an empty graph.
func LongestChain(g Graph, weight func(id string) int64) ([]string, int64, error) {
	order, _, err := g.order()
	if err != nil {
		return nil, 0, err
	}
	deps := map[string][]string{}
	for _, e := range g.Edges {
		deps[e.From] = append(deps[e.From], e.To)
	}
	pos := map[string]int{}
	for k, i := range order {
		pos[g.Nodes[i].ID] = k
	}
	best := map[string]int64{}
	prev := map[string]string{}
	end := ""
	for _, i := range order {
		id := g.Nodes[i].ID
		var top int64
		via := ""
		for _, d := range deps[id] {
			if via == "" || best[d] > top || (best[d] == top && pos[d] < pos[via]) {
				top, via = best[d], d
			}
		}
		best[id] = top + weight(id)
		if via != "" {
			prev[id] = via
		}
		if end == "" || best[id] > best[end] {
			end = id
		}
	}
	if end == "" {
		return nil, 0, nil
	}
	var ids []string
	for id := end; id != ""; id = prev[id] {
		ids = append([]string{id}, ids...)
	}
	return ids, best[end], nil
}

// DependentChains returns, for every node of g, the number of not-done nodes on the longest
// path that starts at the node and follows dependents (edges run from dependent to
// dependency), the node itself included. A done node counts 0 and ends a chain: its
// dependents still count from their own start, but a chain does not continue through it.
// A cycle is an error that names a node on it.
func DependentChains(g Graph, done func(id string) bool) (map[string]int, error) {
	known := map[string]bool{}
	for _, n := range g.Nodes {
		if known[n.ID] {
			return nil, fmt.Errorf("graph: node %q appears twice", n.ID)
		}
		known[n.ID] = true
	}
	dependents := map[string][]string{}
	for _, e := range g.Edges {
		if !known[e.From] {
			return nil, fmt.Errorf("graph: edge from unknown node %q", e.From)
		}
		if !known[e.To] {
			return nil, fmt.Errorf("graph: %q depends on unknown node %q", e.From, e.To)
		}
		dependents[e.To] = append(dependents[e.To], e.From)
	}
	isDone := map[string]bool{}
	for _, n := range g.Nodes {
		isDone[n.ID] = done(n.ID)
	}
	chains := map[string]int{}
	const (
		onPath  = 1
		settled = 2
	)
	state := map[string]int{}
	var visit func(id string) error
	visit = func(id string) error {
		switch state[id] {
		case onPath:
			return fmt.Errorf("graph: %q is on a dependency cycle", id)
		case settled:
			return nil
		}
		state[id] = onPath
		best := 0
		for _, d := range dependents[id] {
			if err := visit(d); err != nil {
				return err
			}
			if !isDone[id] {
				best = max(best, chains[d])
			}
		}
		state[id] = settled
		if isDone[id] {
			chains[id] = 0
		} else {
			chains[id] = 1 + best
		}
		return nil
	}
	for _, n := range g.Nodes {
		if err := visit(n.ID); err != nil {
			return nil, err
		}
	}
	return chains, nil
}
