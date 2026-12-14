package tui

import (
	"slices"
	"strings"
	"testing"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/needs"
)

// prcTUIList is the `mill review comments g1/v --json` document the fake runner prints: a line
// comment (new), a file comment (confirmed) and a comment on the whole PR (ignored).
const prcTUIList = `{"schema":"mill/pr-comments-list@1","task":"g1/v","comments":[
{"task_id":"g1/v","comment_id":"c1","author":"ann","path":"main.go","line":12,"body":"rename this variable","state":"new"},
{"task_id":"g1/v","comment_id":"c2","author":"bob","path":"README.md","body":"typo in the title","state":"confirmed"},
{"task_id":"g1/v","comment_id":"c3","author":"cy","body":"please add tests","state":"ignored"}]}`

var prcTUIListArgs = []string{"review", "comments", "g1/v", "--json"}

// prcTUIRig is actModel with a pr-comments item for g1/v and the comment list scripted.
func prcTUIRig(t *testing.T) *actRig {
	t.Helper()
	r := actModel(t, actStore(t))
	r.f.Script(FakeResult{Stdout: prcTUIList}, prcTUIListArgs...)
	items := append(actItems(), needs.Item{Kind: needs.KindPRComments, GoalID: "g1", TaskID: "g1/v",
		Title: "V", What: "3 new PR comments", PRURL: "https://example.test/pr/1"})
	r.items.Store(&items)
	asyncSettle(r.m, r.m.poll())
	return r
}

// prcTUIOpen focuses Needs you, selects the pr-comments item and presses enter.
func prcTUIOpen(t *testing.T, r *actRig) {
	t.Helper()
	press(r.m, "tab", "tab")
	for range len(r.m.needs.items) {
		if _, it := r.m.needs.selected(); it.Kind == needs.KindPRComments {
			prcTUIDrain(r.m, press(r.m, "enter"))
			return
		}
		press(r.m, "down")
	}
	t.Fatal("no pr-comments item in the Needs you pane")
}

// prcTUIDrain runs cmd and feeds the comment list's and the commands' messages back to the
// model, following the commands they return.
func prcTUIDrain(m *Model, cmd tea.Cmd) {
	if cmd == nil {
		return
	}
	switch msg := cmd().(type) {
	case tea.BatchMsg:
		for _, c := range msg {
			prcTUIDrain(m, c)
		}
	case prCommentsMsg, procDoneMsg, snapshotMsg:
		_, next := m.Update(msg)
		prcTUIDrain(m, next)
	}
}

// prcTUISpace presses space as a terminal sends it.
func prcTUISpace(m *Model) {
	m.Update(tea.KeyMsg{Type: tea.KeySpace, Runes: []rune{' '}})
}

// prcTUIListReads counts the captures of the comment list.
func prcTUIListReads(f *FakeRunner) int {
	n := 0
	for _, c := range f.Calls() {
		if c.Method == "Capture" && slices.Equal(c.Args, prcTUIListArgs) {
			n++
		}
	}
	return n
}

func TestPRCommentsEnterOpensListWithStateLocationAndBody(t *testing.T) {
	t.Parallel()
	r := prcTUIRig(t)
	prcTUIOpen(t, r)
	if r.m.overlay != overlayPRComments {
		t.Fatalf("overlay = %d, want the PR comments list", r.m.overlay)
	}
	if prcTUIListReads(r.f) != 1 {
		t.Fatalf("calls = %v, want one capture of mill review comments g1/v --json", r.f.Calls())
	}
	v := screen(r.m)
	for _, want := range []string{
		"new", "main.go:12", "rename this variable",
		"confirmed", "README.md", "typo in the title",
		"ignored", "(whole PR)", "please add tests",
		"space tick", "c send back", "x ignore", "esc back",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("the comment list lacks %q:\n%s", want, v)
		}
	}
}

func TestPRCommentsSpaceTicksAndCRunsReviewChangesWithTickedIDs(t *testing.T) {
	t.Parallel()
	r := prcTUIRig(t)
	prcTUIOpen(t, r)
	prcTUISpace(r.m) // tick c1
	press(r.m, "down")
	prcTUISpace(r.m) // tick c2
	press(r.m, "down")
	prcTUISpace(r.m) // tick c3
	prcTUISpace(r.m) // untick c3
	if v := screen(r.m); strings.Count(v, "[x]") != 2 || strings.Count(v, "[ ]") != 1 {
		t.Errorf("want two ticked comments and one unticked:\n%s", v)
	}
	prcTUIDrain(r.m, press(r.m, "c"))
	want := []string{"review", "changes", "g1/v", "--comments", "c1,c2"}
	if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], want) {
		t.Errorf("starts = %q, want [%q]", got, want)
	}
}

func TestPRCommentsXRunsReviewCommentsIgnoreWithTickedIDs(t *testing.T) {
	t.Parallel()
	r := prcTUIRig(t)
	prcTUIOpen(t, r)
	press(r.m, "down", "down")
	prcTUISpace(r.m) // tick c3
	prcTUIDrain(r.m, press(r.m, "x"))
	want := []string{"review", "comments", "g1/v", "--ignore", "c3"}
	if got := starts(r.f); len(got) != 1 || !slices.Equal(got[0], want) {
		t.Errorf("starts = %q, want [%q]", got, want)
	}
}

func TestPRCommentsNothingTickedRunsNoCommand(t *testing.T) {
	t.Parallel()
	r := prcTUIRig(t)
	prcTUIOpen(t, r)
	prcTUISpace(r.m)
	prcTUISpace(r.m) // tick and untick: nothing ticked
	before := len(r.f.Calls())
	for _, k := range []string{"c", "x"} {
		prcTUIDrain(r.m, press(r.m, k))
	}
	if got := r.f.Calls()[before:]; len(got) != 0 {
		t.Errorf("calls = %v, want none with nothing ticked", got)
	}
	if v := screen(r.m); !strings.Contains(v, "tick comments with space first") {
		t.Errorf("the screen lacks the hint to tick comments first:\n%s", v)
	}
	if r.m.overlay != overlayPRComments {
		t.Errorf("overlay = %d, want the comment list to stay open", r.m.overlay)
	}
}

func TestPRCommentsListRefreshesAfterAction(t *testing.T) {
	t.Parallel()
	r := prcTUIRig(t)
	prcTUIOpen(t, r)
	prcTUISpace(r.m) // tick c1
	r.f.Script(FakeResult{Stdout: strings.Replace(prcTUIList, `"state":"new"`, `"state":"sent"`, 1)}, prcTUIListArgs...)
	prcTUIDrain(r.m, press(r.m, "c"))
	if n := prcTUIListReads(r.f); n != 2 {
		t.Errorf("the comment list was read %d times, want 2 (open and after the action)", n)
	}
	v := screen(r.m)
	if !strings.Contains(v, "[ ] sent      main.go:12") {
		t.Errorf("the comment list does not show the refreshed state sent:\n%s", v)
	}
	if strings.Contains(v, "[x]") {
		t.Errorf("a comment is still ticked after the action:\n%s", v)
	}
}

func TestPRCommentsEscReturnsToDashboard(t *testing.T) {
	t.Parallel()
	r := prcTUIRig(t)
	prcTUIOpen(t, r)
	prcTUIDrain(r.m, press(r.m, "esc"))
	if r.m.overlay != overlayNone {
		t.Errorf("overlay = %d, want the dashboard after esc", r.m.overlay)
	}
	if v := screen(r.m); !strings.Contains(v, "Needs you") || strings.Contains(v, "space tick") {
		t.Errorf("esc did not return to the dashboard:\n%s", v)
	}
}

func TestPRCommentsEnterOnOtherItemOpensTaskDetail(t *testing.T) {
	t.Parallel()
	r := prcTUIRig(t)
	press(r.m, "tab", "tab")
	for range len(r.m.needs.items) {
		if _, it := r.m.needs.selected(); it.Kind == needs.KindApproveTask {
			break
		}
		press(r.m, "down")
	}
	drain(r.m, press(r.m, "enter"))
	if r.m.overlay != overlayDetail {
		t.Errorf("overlay = %d, want the task detail for an approve item", r.m.overlay)
	}
	if prcTUIListReads(r.f) != 0 {
		t.Errorf("the comment list was read for an approve item: %v", r.f.Calls())
	}
}
