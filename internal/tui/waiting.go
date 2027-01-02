package tui

import (
	"strings"

	"github.com/charmbracelet/lipgloss"

	"github.com/msidorkevich/mill/internal/store"
)

// waitingNote is the short form of a task's waiting reason shown on its Tasks pane row: the reason up to its first ';', with "<goal>/<id>" of the same goal's tasks
// shortened to "<id>", cut to maxW columns with '…'. It returns "" when nothing fits.
func waitingNote(goal, reason string, maxW int) string {
	if i := strings.IndexByte(reason, ';'); i >= 0 {
		reason = reason[:i]
	}
	reason = strings.TrimSpace(reason)
	if goal != "" {
		reason = wrdShortenIDs(goal, reason)
	}
	if maxW <= 0 || reason == "" {
		return ""
	}
	if lipgloss.Width(reason) <= maxW {
		return reason
	}
	var b strings.Builder
	w := 0
	for _, r := range reason {
		rw := lipgloss.Width(string(r))
		if w+rw > maxW-1 {
			break
		}
		b.WriteRune(r)
		w += rw
	}
	return b.String() + "…"
}

// rowWaiting is what t waits on, as its Tasks pane row and its detail show it: the wait of a
// pending, ci-green or approved queued task, and any dead wait; "" otherwise, and always "" for
// a mergeable task, which waits only for its review.
func rowWaiting(t goalTask) string {
	if t.Status == store.TaskMergeable {
		return ""
	}
	if t.WaitDead || t.Status == store.TaskCIGreen || t.Status == store.TaskPending || t.Status == store.TaskVerified && t.Approved {
		return t.Waiting
	}
	return ""
}

// trpRowNote is the wait t's Tasks pane row shows, given merge, the text of the task's waiting
// merge item ("" if none). The merge text replaces rowWaiting, except on a mergeable task (no
// wait at all), a dead wait and a ci-green task with a derived wait.
func trpRowNote(t goalTask, merge string) string {
	why := rowWaiting(t)
	switch {
	case t.Status == store.TaskMergeable, t.WaitDead, t.Status == store.TaskCIGreen && why != "", merge == "":
		return why
	}
	return merge // a PR that waits to be merged: its waiting text replaces a merge hint
}

// wrdShortenIDs replaces each "<goal>/" that starts a word of s with "", so the same goal's
// task ids read as their short ids. A longer goal id ("g12/" for goal "g1") is left alone.
func wrdShortenIDs(goal, s string) string {
	prefix := goal + "/"
	var b strings.Builder
	for {
		i := strings.Index(s, prefix)
		if i < 0 {
			b.WriteString(s)
			return b.String()
		}
		if i > 0 && wrdIDChar(s[i-1]) {
			b.WriteString(s[:i+len(prefix)])
		} else {
			b.WriteString(s[:i])
		}
		s = s[i+len(prefix):]
	}
}

// wrdIDChar reports whether c can be part of a goal or task id.
func wrdIDChar(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '/' || c == '.'
}
