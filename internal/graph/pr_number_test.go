package graph

import (
	"strings"
	"testing"
	"unicode/utf8"
)

// prGraph is one root task with the given status and PR number, drawn under nothing.
func prGraph(status, pr string) Graph {
	return Graph{Nodes: []Node{{ID: "t", Label: "t", Status: status, PR: pr}}}
}

func TestPRNumberShownForPRStatuses(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"published", "ci-green", "ci-red", "mergeable"} {
		want := s + " #1650"
		out := renderString(t, prGraph(s, "1650"), false)
		if !strings.Contains(out, want) {
			t.Errorf("%s with PR 1650: want %q in RenderTree:\n%s", s, want, out)
		}
		lines := DashboardTreeLines(mustTree(t, prGraph(s, "1650")), false)
		if len(lines) != 1 || !strings.HasSuffix(lines[0], want) {
			t.Errorf("%s with PR 1650: want dashboard line ending %q, got %q", s, want, lines)
		}
	}
}

func TestPRNumberPlainStatusWithoutPR(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"published", "ci-green", "ci-red", "mergeable"} {
		out := renderString(t, prGraph(s, ""), false)
		if strings.Contains(out, "#") || !strings.HasSuffix(strings.TrimSuffix(out, "\n"), s) {
			t.Errorf("%s without PR: want plain status, got %q", s, out)
		}
		lines := DashboardTreeLines(mustTree(t, prGraph(s, "")), false)
		if len(lines) != 1 || !strings.HasSuffix(lines[0], s) || strings.Contains(lines[0], "#") {
			t.Errorf("%s without PR: want plain dashboard status, got %q", s, lines)
		}
	}
}

func TestPRNumberNotShownForOtherStatuses(t *testing.T) {
	t.Parallel()
	for _, s := range []string{"landed", "verified", "pending", "running", "blocked", "failed", "dropped"} {
		out := renderString(t, prGraph(s, "1650"), false)
		if strings.Contains(out, "#1650") {
			t.Errorf("%s with PR 1650 shows the number: %q", s, out)
		}
		if !strings.HasSuffix(strings.TrimSuffix(out, "\n"), s) {
			t.Errorf("%s with PR 1650: want plain status, got %q", s, out)
		}
	}
}

func TestPRNumberTakesStatusColour(t *testing.T) {
	t.Parallel()
	out := renderString(t, prGraph("mergeable", "1650"), true)
	check(t, out, "\x1b[32;1m◈\x1b[0m t  \x1b[32;1mmergeable #1650\x1b[0m\n")
	out = renderString(t, prGraph("ci-red", "7"), true)
	check(t, out, "\x1b[31m◆\x1b[0m t  \x1b[31mci-red #7\x1b[0m\n")
}

func TestPRNumberRowCopiesPR(t *testing.T) {
	t.Parallel()
	rows, err := Tree(prGraph("published", "1650"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 1 || rows[0].PR != "1650" {
		t.Errorf("row PR = %+v, want 1650", rows)
	}
}

func TestPRNumberNotInMermaidOrCounts(t *testing.T) {
	t.Parallel()
	g := prGraph("ci-green", "1650")
	if out := mermaid(t, g); strings.Contains(out, "1650") {
		t.Errorf("Mermaid shows the PR number:\n%s", out)
	}
	check(t, Counts(g), "1 task: 1 ci-green")
}

func TestPRNumberFollowsJoinsAndWaitsFor(t *testing.T) {
	t.Parallel()
	g := Graph{
		Nodes: []Node{
			{ID: "a", Label: "a", Status: "landed"},
			{ID: "b", Label: "b", Status: "published", PR: "12"},
			{ID: "c", Label: "c", Status: "running"},
			{ID: "d", Label: "d", Status: "published", PR: "12"},
		},
		Edges: []Edge{{"b", "a"}, {"c", "a"}, {"d", "b"}, {"d", "c"}},
	}
	out := renderString(t, g, false)
	if !strings.Contains(out, "published #12  ⇐ joins b, c\n") {
		t.Errorf("want the join note after the PR number:\n%s", out)
	}
	// b hangs under p; it waits for the running r and not for the mergeable m.
	g = Graph{
		Nodes: []Node{
			{ID: "p", Label: "p", Status: "verified"},
			{ID: "m", Label: "m", Status: "mergeable", PR: "9"},
			{ID: "r", Label: "r", Status: "running"},
			{ID: "b", Label: "b", Status: "published", PR: "13"},
		},
		Edges: []Edge{{"b", "p"}, {"b", "m"}, {"b", "r"}},
	}
	out = renderString(t, g, false)
	if !strings.Contains(out, "mergeable #9") || !strings.Contains(out, "published #13  + waits for r\n") {
		t.Errorf("want mergeable #9 and published #13 waiting for r only:\n%s", out)
	}
}

func TestPRNumberStatusColumnAlignedAcrossRows(t *testing.T) {
	t.Parallel()
	g := Graph{Nodes: []Node{
		{ID: "a", Label: "a", Status: "published", PR: "1650"},
		{ID: "bb", Label: "bb", Status: "verified"},
		{ID: "ccc", Label: "ccc", Status: "mergeable", PR: "7"},
		{ID: "d", Label: "d", Status: "ci-green"},
		{ID: "e", Label: "e", Status: "landed", PR: "99"},
	}}
	statusWord := map[string]string{"a": "published", "bb": "verified", "ccc": "mergeable", "d": "ci-green", "e": "landed"}
	lines := strings.Split(strings.TrimSuffix(renderString(t, g, false), "\n"), "\n")
	if len(lines) != len(g.Nodes) {
		t.Fatalf("got %d lines, want %d:\n%s", len(lines), len(g.Nodes), strings.Join(lines, "\n"))
	}
	want := -1
	for i, line := range lines {
		word := statusWord[g.Nodes[i].ID]
		at := strings.Index(line, word)
		if at < 0 {
			t.Fatalf("no %s in %q", word, line)
		}
		col := utf8.RuneCountInString(line[:at])
		if want < 0 {
			want = col
		}
		if col != want {
			t.Errorf("row %q: status column %d, want %d", line, col, want)
		}
	}
	dash := DashboardTreeLines(mustTree(t, g), false)
	for i, line := range dash {
		if i == 0 {
			want = utf8.RuneCountInString(line[:strings.Index(line, statusWord[g.Nodes[0].ID])])
		}
		at := strings.Index(line, statusWord[g.Nodes[i].ID])
		if at < 0 {
			continue
		}
		if col := utf8.RuneCountInString(line[:at]); col != want {
			t.Errorf("dashboard row %q: status column %d, want %d", line, col, want)
		}
	}
}

// mustTree returns the rows of g, failing the test when g is not a valid graph.
func mustTree(t *testing.T, g Graph) []Row {
	t.Helper()
	rows, err := Tree(g)
	if err != nil {
		t.Fatal(err)
	}
	return rows
}
