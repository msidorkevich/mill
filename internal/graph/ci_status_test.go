package graph

import (
	"regexp"
	"strings"
	"testing"
)

// gcsGraph is a landed root a with ci-green task g and ci-red task r under it, and running b
// depending on a and on g and r (so its waits-for list would name them if they were not done).
func gcsGraph() Graph {
	return Graph{
		Nodes: []Node{
			{ID: "a", Label: "a", Status: "landed"},
			{ID: "g", Label: "g", Status: "ci-green"},
			{ID: "r", Label: "r", Status: "ci-red"},
			{ID: "b", Label: "b", Status: "running"},
		},
		Edges: []Edge{{"g", "a"}, {"r", "a"}, {"b", "a"}, {"b", "g"}, {"b", "r"}},
	}
}

func TestCIStatusCountsKnownInStatusOrder(t *testing.T) {
	t.Parallel()
	g := Graph{Nodes: []Node{
		{ID: "p", Label: "p", Status: "published"},
		{ID: "r", Label: "r", Status: "ci-red"},
		{ID: "l", Label: "l", Status: "landed"},
		{ID: "g", Label: "g", Status: "ci-green"},
	}}
	check(t, Counts(g), "4 tasks: 1 landed, 1 ci-green, 1 ci-red, 1 published")
}

func TestCIStatusHasMarkAndStatusOrderPosition(t *testing.T) {
	t.Parallel()
	got := statusOrder[:5]
	check(t, strings.Join(got, ","), "landed,mergeable,ci-green,ci-red,published")
	for _, s := range []string{"ci-green", "ci-red"} {
		if Mark(s) != "◆" {
			t.Errorf("Mark(%q) = %q, want ◆", s, Mark(s))
		}
	}
}

func TestCIStatusCountsMergeableAfterLandedBeforeCIGreen(t *testing.T) {
	t.Parallel()
	g := Graph{Nodes: []Node{
		{ID: "g", Label: "g", Status: "ci-green"},
		{ID: "m", Label: "m", Status: "mergeable"},
		{ID: "l", Label: "l", Status: "landed"},
	}}
	check(t, Counts(g), "3 tasks: 1 landed, 1 mergeable, 1 ci-green")
}

func TestCIStatusMergeableDrawsMarkAndStatusInBoldGreen(t *testing.T) {
	t.Parallel()
	out := renderString(t, Graph{Nodes: []Node{{ID: "m", Label: "m", Status: "mergeable"}}}, true)
	check(t, out, "\x1b[32;1m◈\x1b[0m m  \x1b[32;1mmergeable\x1b[0m\n")
}

func TestCIStatusWaitsForSkipsMergeable(t *testing.T) {
	t.Parallel()
	// b hangs under r, so the mergeable m is an extra dependency of b.
	g := Graph{
		Nodes: []Node{
			{ID: "r", Label: "r", Status: "verified"},
			{ID: "m", Label: "m", Status: "mergeable"},
			{ID: "b", Label: "b", Status: "running"},
		},
		Edges: []Edge{{"b", "r"}, {"b", "m"}},
	}
	rows, err := Tree(g)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Label == "b" && len(r.WaitsFor) != 0 {
			t.Errorf("b waits for %v, want nothing: mergeable is done", r.WaitsFor)
		}
	}
	if out := renderString(t, g, false); strings.Contains(out, "waits for") {
		t.Errorf("waits-for shown for mergeable:\n%s", out)
	}
}

func TestCIStatusMermaidMergeableClass(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: []Node{
			{ID: "l", Label: "l", Status: "landed"},
			{ID: "m", Label: "m", Status: "mergeable"},
			{ID: "g", Label: "g", Status: "ci-green"},
		},
		Edges: []Edge{{"m", "l"}, {"g", "l"}},
	}
	out := mermaid(t, g)
	var landed, mergeable, green string
	for _, line := range strings.Split(out, "\n") {
		switch {
		case strings.HasPrefix(line, "  classDef mergeable "):
			mergeable = strings.TrimPrefix(line, "  classDef mergeable ")
		case strings.HasPrefix(line, "  classDef landed "):
			landed = strings.TrimPrefix(line, "  classDef landed ")
		case strings.HasPrefix(line, "  classDef ci_green "):
			green = strings.TrimPrefix(line, "  classDef ci_green ")
		}
	}
	if mergeable == "" {
		t.Fatalf("no classDef mergeable in:\n%s", out)
	}
	if mergeable == landed || mergeable == green {
		t.Errorf("mergeable classDef %q must differ from landed %q and ci-green %q", mergeable, landed, green)
	}
	for _, want := range []string{"  m[\"m<br/>mergeable\"]", "  class m mergeable"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}

func TestCIGreenRenderTreeDrawsGreen(t *testing.T) {
	t.Parallel()
	out := renderString(t, Graph{Nodes: []Node{{ID: "g", Label: "g", Status: "ci-green"}}}, true)
	check(t, out, "\x1b[32m◆\x1b[0m g  \x1b[32mci-green\x1b[0m\n")
}

func TestCIRedRenderTreeDrawsRed(t *testing.T) {
	t.Parallel()
	out := renderString(t, Graph{Nodes: []Node{{ID: "r", Label: "r", Status: "ci-red"}}}, true)
	check(t, out, "\x1b[31m◆\x1b[0m r  \x1b[31mci-red\x1b[0m\n")
}

func TestCIStatusRenderTreeWithoutColourHasMarkAndWord(t *testing.T) {
	t.Parallel()
	out := renderString(t, gcsGraph(), false)
	if strings.Contains(out, "\x1b") {
		t.Errorf("escape in uncoloured output: %q", out)
	}
	for _, s := range []string{"ci-green", "ci-red"} {
		if !strings.Contains(out, "◆ ") || !strings.Contains(out, s) {
			t.Errorf("no ◆ and %s in:\n%s", s, out)
		}
	}
}

func TestCIStatusWaitsForSkipsCIGreenAndCIRed(t *testing.T) {
	t.Parallel()
	rows, err := Tree(gcsGraph())
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if r.Label == "b" && len(r.WaitsFor) != 0 {
			t.Errorf("b waits for %v, want nothing: ci-green and ci-red are done", r.WaitsFor)
		}
	}
	if out := renderString(t, gcsGraph(), false); strings.Contains(out, "waits for") {
		t.Errorf("waits-for shown for ci-green or ci-red:\n%s", out)
	}
}

var gcsClassLine = regexp.MustCompile(`^  classDef (\S+) `)

func TestCIStatusMermaidClassesDefined(t *testing.T) {
	t.Parallel()
	out := mermaid(t, gcsGraph())
	defined := map[string]bool{}
	for _, line := range strings.Split(out, "\n") {
		if m := gcsClassLine.FindStringSubmatch(line); m != nil {
			defined[m[1]] = true
		}
	}
	for _, want := range []string{"ci_green", "ci_red"} {
		if !defined[want] {
			t.Errorf("no classDef %s in:\n%s", want, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if !strings.HasPrefix(line, "  class ") {
			continue
		}
		fields := strings.Fields(line)
		if name := fields[len(fields)-1]; !defined[name] {
			t.Errorf("class %q used but not defined in:\n%s", name, out)
		}
	}
	for _, line := range strings.Split(out, "\n") {
		if (strings.HasPrefix(line, "  class ") || strings.HasPrefix(line, "  classDef ")) && strings.Contains(line, "-") {
			t.Errorf("dashed class name in %q", line)
		}
	}
	for _, want := range []string{"  g[\"g<br/>ci-green\"]", "  r[\"r<br/>ci-red\"]", "  class g ci_green", "  class r ci_red"} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
}
