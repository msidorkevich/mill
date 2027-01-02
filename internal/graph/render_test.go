package graph

import (
	"bytes"
	"embed"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

//go:embed testdata/*.golden
var goldens embed.FS

// renderG55 is the g55 goal: all tasks pending but restack-engine, which landed.
func renderG55() Graph {
	return Graph{
		Nodes: []Node{
			{ID: "restack-engine", Label: "restack-engine", Status: "landed"},
			{ID: "sync-uses-engine", Label: "sync-uses-engine", Status: "pending"},
			{ID: "keep-uses-engine", Label: "keep-uses-engine", Status: "pending"},
			{ID: "rebase-reprepare-resolve", Label: "rebase-reprepare-resolve", Status: "pending"},
			{ID: "restack-resolve-e2e", Label: "restack-resolve-e2e", Status: "pending"},
			{ID: "readme-resolve-path", Label: "readme-resolve-path", Status: "pending"},
		},
		Edges: []Edge{
			{"sync-uses-engine", "restack-engine"},
			{"keep-uses-engine", "sync-uses-engine"},
			{"rebase-reprepare-resolve", "restack-engine"},
			{"restack-resolve-e2e", "keep-uses-engine"},
			{"restack-resolve-e2e", "rebase-reprepare-resolve"},
			{"restack-resolve-e2e", "restack-engine"},
			{"readme-resolve-path", "keep-uses-engine"},
			{"readme-resolve-path", "rebase-reprepare-resolve"},
		},
	}
}

// renderDiamond is a fan-out from a to b and c, joined again by d.
func renderDiamond() Graph {
	return Graph{
		Nodes: []Node{{ID: "a", Label: "a", Status: "landed"}, {ID: "b", Label: "b", Status: "verified"}, {ID: "c", Label: "c", Status: "running"}, {ID: "d", Label: "d", Status: "pending"}},
		Edges: []Edge{{"b", "a"}, {"c", "a"}, {"d", "b"}, {"d", "c"}},
	}
}

// renderString renders g's tree.
func renderString(t *testing.T, g Graph, color bool) string {
	t.Helper()
	rows, err := Tree(g)
	if err != nil {
		t.Fatal(err)
	}
	var b strings.Builder
	if err := RenderTree(&b, rows, color); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

// renderGolden compares got with testdata/name, read from the embedded goldens.
func renderGolden(t *testing.T, name, got string) {
	t.Helper()
	want, err := goldens.ReadFile("testdata/" + name)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("got:\n%s\nwant (testdata/%s):\n%s", got, name, want)
	}
}

func TestRenderTreeG55Golden(t *testing.T) {
	t.Parallel()
	renderGolden(t, "tree-g55.golden", renderString(t, renderG55(), false))
}

func TestRenderTreeDiamondJoinGolden(t *testing.T) {
	t.Parallel()
	renderGolden(t, "tree-diamond.golden", renderString(t, renderDiamond(), false))
}

func TestRenderTreeTrimsTrailingSpaces(t *testing.T) {
	t.Parallel()
	for _, line := range strings.Split(renderString(t, renderG55(), false), "\n") {
		if strings.HasSuffix(line, " ") {
			t.Errorf("trailing space in %q", line)
		}
	}
}

func TestRenderTreeColoursMarkAndStatus(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"landed": "32", "mergeable": "32;1", "ci-green": "32", "ci-red": "31", "published": "34", "verified": "34", "running": "33",
		"pending": "90", "blocked": "31", "failed": "31", "dropped": "2",
	}
	var g Graph
	for _, s := range statusOrder {
		g.Nodes = append(g.Nodes, Node{ID: "t-" + s, Label: "t-" + s, Status: s})
	}
	lines := strings.Split(strings.TrimSuffix(renderString(t, g, true), "\n"), "\n")
	if len(lines) != len(statusOrder) {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(statusOrder), strings.Join(lines, "\n"))
	}
	for i, s := range statusOrder {
		sgr := "\x1b[" + want[s] + "m"
		mark := sgr + Mark(s) + "\x1b[0m"
		word := sgr + s + "\x1b[0m"
		if !strings.Contains(lines[i], mark) || !strings.Contains(lines[i], word) {
			t.Errorf("%s line %q: want mark %q and status %q", s, lines[i], mark, word)
		}
	}
}

func TestRenderTreeColoursBlockedWaitsForRed(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		status string
		red    bool
	}{{"blocked", true}, {"failed", true}, {"pending", false}, {"running", false}} {
		g := renderG55()
		g.Nodes[3].Status = tc.status
		out := renderString(t, g, true)
		red := "+ waits for \x1b[31mrebase-reprepare-resolve\x1b[0m"
		plain := "+ waits for rebase-reprepare-resolve"
		if tc.red && strings.Count(out, red) != 2 {
			t.Errorf("%s: want waits-for in red twice:\n%q", tc.status, out)
		}
		if !tc.red && strings.Count(out, plain) != 2 {
			t.Errorf("%s: want plain waits-for twice:\n%q", tc.status, out)
		}
	}
}

func TestRenderTreeWithoutColourHasNoEscapes(t *testing.T) {
	t.Parallel()
	g := renderG55()
	g.Nodes[3].Status = "blocked"
	for _, out := range []string{renderString(t, g, false), renderString(t, renderDiamond(), false)} {
		if strings.Contains(out, "\x1b") {
			t.Errorf("escape in uncoloured output: %q", out)
		}
	}
}

func TestRenderMarksPerStatus(t *testing.T) {
	t.Parallel()
	want := map[string]string{
		"landed": "✔", "mergeable": "◈", "ci-green": "◆", "ci-red": "◆", "published": "◆", "verified": "◆", "running": "●",
		"pending": "○", "blocked": "✖", "failed": "✖", "dropped": "–",
	}
	for s, m := range want {
		if Mark(s) != m {
			t.Errorf("Mark(%q) = %q, want %q", s, Mark(s), m)
		}
	}
}

func TestUseColorOffWithNoColorEvenWhenForced(t *testing.T) {
	t.Parallel()
	if UseColor(os.Stdout, "1", true) || UseColor(&bytes.Buffer{}, "1", true) {
		t.Error("UseColor with NO_COLOR set = true, want false")
	}
}

func TestUseColorOffForBufferWithoutForce(t *testing.T) {
	t.Parallel()
	if UseColor(&bytes.Buffer{}, "", false) {
		t.Error("UseColor(bytes.Buffer) = true, want false")
	}
	f, err := os.Create(filepath.Join(t.TempDir(), "out"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if UseColor(f, "", false) {
		t.Error("UseColor(regular file) = true, want false")
	}
}

func TestUseColorOnWithForce(t *testing.T) {
	t.Parallel()
	if !UseColor(&bytes.Buffer{}, "", true) {
		t.Error("UseColor with force = false, want true")
	}
}

// renderPhases is a landed root with running children in each phase, one without a phase,
// and a pending one with a stale phase, to show phases beside other statuses.
func renderPhases() Graph {
	g := Graph{Nodes: []Node{{ID: "root", Label: "root", Status: "landed"}}}
	for _, n := range []Node{
		{ID: "impl", Label: "impl", Status: "running", Phase: "implement"},
		{ID: "gate", Label: "gate", Status: "running", Phase: "gate"},
		{ID: "loadwait", Label: "loadwait", Status: "running", Phase: "waiting for load"},
		{ID: "verify-it", Label: "verify-it", Status: "running", Phase: "verify"},
		{ID: "mergecheck", Label: "mergecheck", Status: "running", Phase: "merge-check"},
		{ID: "fix", Label: "fix", Status: "running", Phase: "fixing"},
		{ID: "restack", Label: "restack", Status: "running", Phase: "restacking"},
		{ID: "prep", Label: "prep", Status: "running", Phase: "prepare"},
		{ID: "bare", Label: "bare", Status: "running"},
		{ID: "wait", Label: "wait", Status: "pending", Phase: "gate"},
	} {
		g.Nodes = append(g.Nodes, n)
		g.Edges = append(g.Edges, Edge{n.ID, "root"})
	}
	return g
}

func TestRenderTreePhasesGolden(t *testing.T) {
	t.Parallel()
	renderGolden(t, "tree-phases.golden", renderString(t, renderPhases(), false))
}

// phaseLines maps each row's label to its rendered line.
func phaseLines(t *testing.T, color bool) map[string]string {
	t.Helper()
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(renderString(t, renderPhases(), color), "\n"), "\n") {
		f := strings.Fields(strings.TrimPrefix(strings.TrimPrefix(line, "├─ "), "└─ "))
		out[f[1]] = line
	}
	return out
}

func TestRenderTreeRunningPhaseShowsInStatusColumn(t *testing.T) {
	t.Parallel()
	lines := phaseLines(t, false)
	for label, want := range map[string]string{
		"impl": "running (implement)", "gate": "running (gate)",
		"loadwait": "running (waiting for load)", "verify-it": "running (verify)",
		"mergecheck": "running (merge-check)",
		"fix":        "running (fixing)", "restack": "running (restacking)", "prep": "running (prepare)",
	} {
		if !strings.HasSuffix(lines[label], "  "+want) {
			t.Errorf("%s line %q: want status %q", label, lines[label], want)
		}
	}
	if !strings.HasSuffix(lines["bare"], "  running") {
		t.Errorf("running without phase: %q, want plain running", lines["bare"])
	}
	if !strings.HasSuffix(lines["wait"], "  pending") || !strings.Contains(lines["wait"], Mark("pending")) {
		t.Errorf("pending with a phase: %q, want it drawn as plain pending", lines["wait"])
	}
}

func TestRenderTreePhaseMarksDifferWithoutColour(t *testing.T) {
	t.Parallel()
	g := Graph{Nodes: []Node{
		{ID: "i", Label: "i", Status: "running", Phase: "implement"},
		{ID: "g", Label: "g", Status: "running", Phase: "gate"},
		{ID: "l", Label: "l", Status: "running", Phase: "waiting for load"},
		{ID: "v", Label: "v", Status: "running", Phase: "verify"},
		{ID: "m", Label: "m", Status: "running", Phase: "merge-check"},
		{ID: "f", Label: "f", Status: "running", Phase: "fixing"},
		{ID: "r", Label: "r", Status: "running", Phase: "restacking"},
	}}
	out := renderString(t, g, false)
	if strings.Contains(out, "\x1b") {
		t.Fatalf("escape in uncoloured output: %q", out)
	}
	seen := map[string]string{}
	for _, line := range strings.Split(strings.TrimSuffix(out, "\n"), "\n") {
		mark := strings.Fields(line)[0]
		if prev, dup := seen[mark]; dup {
			t.Errorf("mark %q used by %q and %q", mark, prev, line)
		}
		seen[mark] = line
	}
}

func TestRenderTreePhaseColoursDiffer(t *testing.T) {
	t.Parallel()
	lines := phaseLines(t, true)
	for label, want := range map[string]struct{ sgr, mark string }{
		"impl": {"33", "●"}, "gate": {"36", "◐"}, "loadwait": {"36", "◔"}, "verify-it": {"35", "◑"}, "mergecheck": {"35;1", "⧉"}, "fix": {"33;1", "✎"},
		"restack": {"34", "↻"}, "prep": {"33", "●"}, "bare": {"33", "●"},
	} {
		sgr := "\x1b[" + want.sgr + "m"
		if !strings.Contains(lines[label], sgr+want.mark+"\x1b[0m") || !strings.Contains(lines[label], sgr+"running") {
			t.Errorf("%s line %q: want mark %q and status in SGR %s", label, lines[label], want.mark, want.sgr)
		}
	}
}
