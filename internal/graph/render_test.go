package graph

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// renderG55 is the g55 goal: all tasks pending but restack-engine, which landed.
func renderG55() Graph {
	return Graph{
		Nodes: []Node{
			{"restack-engine", "restack-engine", "landed"},
			{"sync-uses-engine", "sync-uses-engine", "pending"},
			{"keep-uses-engine", "keep-uses-engine", "pending"},
			{"rebase-reprepare-resolve", "rebase-reprepare-resolve", "pending"},
			{"restack-resolve-e2e", "restack-resolve-e2e", "pending"},
			{"readme-resolve-path", "readme-resolve-path", "pending"},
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
		Nodes: []Node{{"a", "a", "landed"}, {"b", "b", "verified"}, {"c", "c", "running"}, {"d", "d", "pending"}},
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

// renderGolden compares got with testdata/name.
func renderGolden(t *testing.T, name, got string) {
	t.Helper()
	want, err := os.ReadFile(filepath.Join("testdata", name))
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
		"landed": "32", "published": "34", "verified": "34", "running": "33",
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
		"landed": "✔", "published": "◆", "verified": "◆", "running": "●",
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
