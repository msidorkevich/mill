package plan

import (
	"fmt"
	"path"
	"strings"

	"github.com/msidorkevich/mill/internal/taskspec"
)

// deepChainGap is how many levels shorter the chain without unneeded dependencies must be
// before DeepChainWarnings warns.
const deepChainGap = 2

// DeepChainWarnings warns once when the longest dependency chain is at least two levels longer
// than it would be without the dependencies a task does not need: a test task on a test task,
// and a task on one whose files it neither shares nor names. It is part of WarningsFor.
func (p Plan) DeepChainWarnings() []string {
	return texts(p.DeepChainWarningValues())
}

// DeepChainWarningValues is DeepChainWarnings as values. Tasks holds the ids on the full
// longest chain, first dependency first.
func (p Plan) DeepChainWarningValues() []Warning {
	full := p.longestChain(func(t, d taskspec.Spec) bool { return true })
	reduced := p.longestChain(func(t, d taskspec.Spec) bool { return unneededDependency(t, d) == "" })
	if len(full) < len(reduced)+deepChainGap {
		return nil
	}
	byID := map[string]taskspec.Spec{}
	for _, t := range p.Tasks {
		if _, ok := byID[t.ID]; !ok {
			byID[t.ID] = t
		}
	}
	var unneeded []string
	for i := 1; i < len(full); i++ {
		t, d := byID[full[i]], byID[full[i-1]]
		if reason := unneededDependency(t, d); reason != "" {
			unneeded = append(unneeded, fmt.Sprintf("%q on %q (%s)", t.ID, d.ID, reason))
		}
	}
	return []Warning{{Kind: DeepChain, Tasks: full,
		Text: fmt.Sprintf("the longest dependency chain has %d levels where %d would do: %s; unneeded dependencies on it: %s; depend only on tasks whose code a task needs",
			len(full), len(reduced), strings.Join(full, " -> "), strings.Join(unneeded, ", "))}}
}

// longestChain returns the ids of the longest dependency chain, dependency first, over the
// dependencies for which keep is true. Ties go to the task, and the dependency, that comes
// first in plan order. Unknown ids and dependency cycles are ignored.
func (p Plan) longestChain(keep func(t, d taskspec.Spec) bool) []string {
	index := map[string]int{}
	for i, t := range p.Tasks {
		if _, ok := index[t.ID]; !ok {
			index[t.ID] = i
		}
	}
	depth := make([]int, len(p.Tasks))
	prev := make([]int, len(p.Tasks))
	state := make([]int, len(p.Tasks)) // 0 new, 1 visiting, 2 done
	var visit func(i int)
	visit = func(i int) {
		state[i] = 1
		depth[i], prev[i] = 1, -1
		best := -1
		for _, id := range p.Tasks[i].DependsOn {
			j, ok := index[id]
			if !ok || j == i || state[j] == 1 || !keep(p.Tasks[i], p.Tasks[j]) {
				continue
			}
			if state[j] == 0 {
				visit(j)
			}
			if best < 0 || depth[j] > depth[best] || depth[j] == depth[best] && j < best {
				best = j
			}
		}
		if best >= 0 {
			depth[i], prev[i] = depth[best]+1, best
		}
		state[i] = 2
	}
	end := -1
	for i := range p.Tasks {
		if state[i] == 0 {
			visit(i)
		}
		if end < 0 || depth[i] > depth[end] {
			end = i
		}
	}
	var chain []string
	for i := end; i >= 0; i = prev[i] {
		chain = append([]string{p.Tasks[i].ID}, chain...)
	}
	return chain
}

// unneededDependency returns why the dependency of t on d is not needed, or "" when it is.
func unneededDependency(t, d taskspec.Spec) string {
	if t.Kind == "test" && d.Kind == "test" {
		return "a test task on a test task"
	}
	for _, o := range t.Owns {
		if ownsGlob(d.Owns, o) {
			return ""
		}
	}
	words := append(taskTexts(t), t.Checks...)
	for _, w := range words {
		for _, f := range criterionPaths(w) {
			if ownsMatch(d.Owns, f) || namesOwnsDir(d.Owns, f) {
				return ""
			}
		}
	}
	return "shares and names none of its files"
}

// namesOwnsDir reports whether f is the directory of one of the owns globs.
func namesOwnsDir(owns []string, f string) bool {
	f = strings.TrimSuffix(f, "/")
	for _, o := range owns {
		if dir := path.Dir(o); dir != "." && dir == f {
			return true
		}
	}
	return false
}
