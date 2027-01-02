// Package graph renders a task graph: as a task tree for the terminal (Tree and
// RenderTree, each task under the dependency it continues, joins and extra waits noted)
// and as a Mermaid flowchart. It works on plain nodes and edges so any view of tasks can
// reuse it.
package graph

import (
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// Node is one task in the graph.
type Node struct {
	ID     string // unique within the graph; edges refer to it
	Label  string // what is shown for the node (for tasks: the local id)
	Status string // task status: landed, mergeable, ci-green, ci-red, published, verified, running, pending, blocked, failed, dropped
	Phase  string // what a running task is doing (implement, gate, verify, …); "" when not known
	PR     string // the task's PR number as text ("1650"); "" when none. Shown for published, ci-green, ci-red and mergeable only
}

// Edge says that task From depends on task To.
type Edge struct {
	From string
	To   string
}

// Graph is a set of nodes and the dependency edges between them.
type Graph struct {
	Nodes []Node
	Edges []Edge
}

// statusOrder is the order statuses are counted and styled in.
var statusOrder = []string{"landed", "mergeable", "ci-green", "ci-red", "published", "verified", "running", "pending", "blocked", "failed", "dropped"}

var marks = map[string]string{
	"landed":    "✔",
	"mergeable": "◈",
	"ci-green":  "◆",
	"ci-red":    "◆",
	"published": "◆",
	"verified":  "◆",
	"running":   "●",
	"pending":   "○",
	"blocked":   "✖",
	"failed":    "✖",
	"dropped":   "–",
}

// Mark returns the status mark for status ("?" for an unknown status).
func Mark(status string) string {
	if m, ok := marks[status]; ok {
		return m
	}
	return "?"
}

// order returns the node indexes with every dependency before its dependents, keeping the
// input order where the dependencies allow it, and each node's dependents in that order.
func (g Graph) order() ([]int, map[string][]string, error) {
	index := map[string]int{}
	for i, n := range g.Nodes {
		if _, dup := index[n.ID]; dup {
			return nil, nil, fmt.Errorf("graph: node %q appears twice", n.ID)
		}
		index[n.ID] = i
	}
	deps := make([]map[string]bool, len(g.Nodes))
	for i := range deps {
		deps[i] = map[string]bool{}
	}
	for _, e := range g.Edges {
		from, ok := index[e.From]
		if !ok {
			return nil, nil, fmt.Errorf("graph: edge from unknown node %q", e.From)
		}
		if _, ok := index[e.To]; !ok {
			return nil, nil, fmt.Errorf("graph: %q depends on unknown node %q", e.From, e.To)
		}
		deps[from][e.To] = true
	}
	done := map[string]bool{}
	var out []int
	for len(out) < len(g.Nodes) {
		next := -1
		for i, n := range g.Nodes {
			if done[n.ID] {
				continue
			}
			ready := true
			for d := range deps[i] {
				if !done[d] {
					ready = false
					break
				}
			}
			if ready {
				next = i
				break
			}
		}
		if next < 0 {
			return nil, nil, fmt.Errorf("graph: the dependencies form a cycle")
		}
		done[g.Nodes[next].ID] = true
		out = append(out, next)
	}
	dependents := map[string][]string{}
	for _, i := range out {
		for _, j := range out {
			if deps[j][g.Nodes[i].ID] {
				dependents[g.Nodes[i].ID] = append(dependents[g.Nodes[i].ID], g.Nodes[j].ID)
			}
		}
	}
	return out, dependents, nil
}

// Counts returns the line with the number of nodes by status, e.g.
// "4 tasks: 1 landed, 1 verified, 2 pending".
func Counts(g Graph) string {
	count := map[string]int{}
	for _, n := range g.Nodes {
		count[n.Status]++
	}
	var parts []string
	for _, s := range statuses(count) {
		parts = append(parts, fmt.Sprintf("%d %s", count[s], s))
	}
	noun := "tasks"
	if len(g.Nodes) == 1 {
		noun = "task"
	}
	if len(parts) == 0 {
		return "0 tasks"
	}
	return fmt.Sprintf("%d %s: %s", len(g.Nodes), noun, strings.Join(parts, ", "))
}

// statuses returns the statuses present in count: known ones in statusOrder, then the rest sorted.
func statuses(count map[string]int) []string {
	var out []string
	known := map[string]bool{}
	for _, s := range statusOrder {
		known[s] = true
		if count[s] > 0 {
			out = append(out, s)
		}
	}
	var rest []string
	for s := range count {
		if !known[s] {
			rest = append(rest, s)
		}
	}
	sort.Strings(rest)
	return append(out, rest...)
}

var classDefs = map[string]string{
	"landed":    "fill:#2da44e,stroke:#1a7f37,color:#ffffff",
	"mergeable": "fill:#1a7f37,stroke:#116329,color:#ffffff",
	"ci-green":  "fill:#8ddb8c,stroke:#2da44e,color:#000000",
	"ci-red":    "fill:#ff8182,stroke:#cf222e,color:#000000",
	"published": "fill:#0969da,stroke:#0550ae,color:#ffffff",
	"verified":  "fill:#1b998b,stroke:#137a6f,color:#ffffff",
	"running":   "fill:#f2cc60,stroke:#bf8700,color:#000000",
	"pending":   "fill:#d0d7de,stroke:#8c959f,color:#000000",
	"blocked":   "fill:#cf222e,stroke:#a40e26,color:#ffffff",
	"failed":    "fill:#cf222e,stroke:#a40e26,color:#ffffff",
	"dropped":   "fill:#ffffff,stroke:#8c959f,color:#57606a,stroke-dasharray:5 5",
}

var unsafe = regexp.MustCompile(`[^A-Za-z0-9_]`)

// mermaidIDs maps each node id to a unique id Mermaid accepts.
func mermaidIDs(nodes []Node) map[string]string {
	out := map[string]string{}
	used := map[string]bool{}
	for _, n := range nodes {
		base := unsafe.ReplaceAllString(n.ID, "_")
		if base == "" || strings.EqualFold(base, "end") {
			base = "n_" + base
		}
		id := base
		for k := 2; used[id]; k++ {
			id = fmt.Sprintf("%s_%d", base, k)
		}
		used[id] = true
		out[n.ID] = id
	}
	return out
}

// mermaidClass returns the Mermaid class name of status: Mermaid class names take no dash, so
// "ci-green" becomes "ci_green". The node text keeps the status itself.
func mermaidClass(status string) string {
	return strings.ReplaceAll(status, "-", "_")
}

// Mermaid writes a `flowchart TD` with one node per task labelled with its label and status,
// an edge from each dependency to its dependent, and a classDef per status applied to the nodes.
func Mermaid(w io.Writer, g Graph) error {
	order, dependents, err := g.order()
	if err != nil {
		return err
	}
	ids := mermaidIDs(g.Nodes)
	esc := strings.NewReplacer(`"`, "#quot;", "<", "#lt;", ">", "#gt;")
	var b strings.Builder
	b.WriteString("flowchart TD\n")
	for _, i := range order {
		n := g.Nodes[i]
		fmt.Fprintf(&b, "  %s[\"%s<br/>%s\"]\n", ids[n.ID], esc.Replace(n.Label), esc.Replace(n.Status))
	}
	for _, i := range order {
		id := g.Nodes[i].ID
		for _, d := range dependents[id] {
			fmt.Fprintf(&b, "  %s --> %s\n", ids[id], ids[d])
		}
	}
	byStatus := map[string][]string{}
	count := map[string]int{}
	for _, i := range order {
		n := g.Nodes[i]
		byStatus[n.Status] = append(byStatus[n.Status], ids[n.ID])
		count[n.Status]++
	}
	for _, s := range statuses(count) {
		if def, ok := classDefs[s]; ok {
			fmt.Fprintf(&b, "  classDef %s %s\n", mermaidClass(s), def)
		}
	}
	for _, s := range statuses(count) {
		if _, ok := classDefs[s]; ok {
			fmt.Fprintf(&b, "  class %s %s\n", strings.Join(byStatus[s], ","), mermaidClass(s))
		}
	}
	_, err = io.WriteString(w, b.String())
	return err
}
