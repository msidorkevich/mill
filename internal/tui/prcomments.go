package tui

import (
	"context"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	tea "github.com/charmbracelet/bubbletea"

	"github.com/msidorkevich/mill/internal/store"
)

// prCommentsMsg carries one read of `mill review comments <task> --json`. err holds the
// failure (with the CLI's stderr) of the capture.
type prCommentsMsg struct {
	seq      int
	task     string
	comments []store.PRComment
	err      string
}

// prCommentsView lists the pull request comments of a task (the pr-comments Needs item): space
// ticks a comment, c sends the ticked ones back with `mill review changes --comments` and x
// ignores them with `mill review comments --ignore`.
type prCommentsView struct {
	cmds *commands
	// dir returns the directory the action verb on a task runs in; ok is false when the task's
	// repository is gone (the status line then says why).
	dir      func(verb, task string) (dir string, ok bool)
	task     string
	seq      int
	loaded   bool
	err      string
	comments []store.PRComment
	ticked   map[string]bool
	cursor   int
}

func newPRCommentsView(cmds *commands, dir func(verb, task string) (string, bool)) *prCommentsView {
	return &prCommentsView{cmds: cmds, dir: dir, ticked: map[string]bool{}}
}

// SelectedTask returns the task whose comments are shown.
func (v *prCommentsView) SelectedTask() string { return v.task }

// open shows the comments of task and returns the command that reads them.
func (v *prCommentsView) open(task string) tea.Cmd {
	if task != v.task {
		v.comments, v.ticked, v.cursor = nil, map[string]bool{}, 0
	}
	v.task, v.loaded, v.err = task, false, ""
	return v.refresh()
}

// refresh returns the command that reads the comments through the CLI, or nil when the
// task's repository is gone.
func (v *prCommentsView) refresh() tea.Cmd {
	if v.task == "" {
		return nil
	}
	dir, ok := v.dir("comments", v.task)
	if !ok {
		v.loaded, v.err = true, fmt.Sprintf("the repository of %s is not available", v.task)
		return nil
	}
	v.seq++
	seq, id, r := v.seq, v.task, v.cmds.runner
	return func() tea.Msg {
		args := []string{"review", "comments", id, "--json"}
		stdout, stderr, code, err := r.Capture(context.Background(), dir, args)
		if msg := captureFailure(args, stderr, code, err); msg != "" {
			return prCommentsMsg{seq: seq, task: id, err: msg}
		}
		var doc struct {
			Comments []store.PRComment `json:"comments"`
		}
		if err := json.Unmarshal([]byte(stdout), &doc); err != nil {
			return prCommentsMsg{seq: seq, task: id, err: fmt.Sprintf("mill %s printed invalid JSON: %v", strings.Join(args, " "), err)}
		}
		return prCommentsMsg{seq: seq, task: id, comments: doc.Comments}
	}
}

func (v *prCommentsView) Update(msg tea.Msg) tea.Cmd {
	switch msg := msg.(type) {
	case prCommentsMsg:
		if msg.seq != v.seq || msg.task != v.task {
			return nil
		}
		v.loaded, v.err = true, msg.err
		if msg.err != "" {
			return nil
		}
		v.comments = msg.comments
		ticked := map[string]bool{}
		for _, c := range v.comments {
			if v.ticked[c.ID] {
				ticked[c.ID] = true
			}
		}
		v.ticked = ticked
		v.cursor = min(max(v.cursor, 0), max(len(v.comments)-1, 0))
		return nil
	case procDoneMsg:
		return v.refresh()
	case tea.KeyMsg:
		switch msg.String() {
		case "up":
			v.cursor = max(v.cursor-1, 0)
		case "down":
			v.cursor = min(v.cursor+1, max(len(v.comments)-1, 0))
		case " ", "space":
			if v.cursor < len(v.comments) {
				id := v.comments[v.cursor].ID
				if v.ticked[id] {
					delete(v.ticked, id)
				} else {
					v.ticked[id] = true
				}
			}
		case "c":
			return v.act("changes", "review", "changes", v.task, "--comments")
		case "x":
			return v.act("ignore", "review", "comments", v.task, "--ignore")
		}
	}
	return nil
}

// act starts `mill args... <ticked ids>` for verb; with nothing ticked it runs nothing and
// says how to tick.
func (v *prCommentsView) act(verb string, args ...string) tea.Cmd {
	ids := v.tickedIDs()
	if len(ids) == 0 {
		v.cmds.note("%s: tick comments with space first; nothing was run", verb)
		return nil
	}
	dir, ok := v.dir(verb, v.task)
	if !ok {
		return nil
	}
	v.ticked = map[string]bool{}
	return v.cmds.start(dir, append(args, strings.Join(ids, ","))...)
}

// tickedIDs returns the ticked comment ids in list order.
func (v *prCommentsView) tickedIDs() []string {
	var ids []string
	for _, c := range v.comments {
		if v.ticked[c.ID] {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

// prCommentsHelp is the key help line of the comment list.
const prCommentsHelp = "↑↓ select  space tick  c send back ticked (review changes)  x ignore ticked  esc back"

func (v *prCommentsView) View(width, height int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "PR comments of %s\n\n", v.task)
	switch {
	case v.err != "":
		fmt.Fprintf(&b, "✗ %s\n", v.err)
	case !v.loaded && len(v.comments) == 0:
		b.WriteString("loading…\n")
	case len(v.comments) == 0:
		b.WriteString("no PR comments\n")
	}
	var rows []string
	cursorRow := 0
	for i, c := range v.comments {
		mark := "  "
		if i == v.cursor {
			mark = "> "
			cursorRow = len(rows)
		}
		tick := "[ ]"
		if v.ticked[c.ID] {
			tick = "[x]"
		}
		author := c.Author
		if author == "" {
			author = "-"
		}
		rows = append(rows, fmt.Sprintf("%s%s %-9s %s  %s  %s", mark, tick, c.State, prCommentWhere(c), author, c.ID))
		for _, l := range strings.Split(strings.TrimRight(c.Body, "\n"), "\n") {
			rows = append(rows, "        "+l)
		}
	}
	used := strings.Count(b.String(), "\n") + 2 // the blank line and the help line
	if len(rows) > 0 {
		b.WriteString(window(rows, cursorRow, max(1, height-used)))
		if !strings.HasSuffix(b.String(), "\n") {
			b.WriteString("\n")
		}
	}
	b.WriteString("\n" + prCommentsHelp + "\n")
	return clip(b.String(), width, height)
}

// prCommentWhere is path:line of a comment, its path without a line, or "(whole PR)" for a
// comment on the whole pull request.
func prCommentWhere(c store.PRComment) string {
	switch {
	case c.Path != "" && c.Line > 0:
		return c.Path + ":" + strconv.Itoa(c.Line)
	case c.Path != "":
		return c.Path
	}
	return "(whole PR)"
}
