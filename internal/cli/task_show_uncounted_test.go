package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// tsuAppend records one event of task g1/a the way the pipeline writes it.
func tsuAppend(t *testing.T, root, kind string, data any) {
	t.Helper()
	if _, err := openTestStore(t, root).AppendEvent(context.Background(), kind, "", "g1/a", data); err != nil {
		t.Fatal(err)
	}
}

// tsuNoteLines returns the lines of out that are attempt notes: they start with "  attempt ".
func tsuNoteLines(out string) []string {
	var lines []string
	for _, l := range strings.Split(out, "\n") {
		if strings.HasPrefix(l, "  attempt ") {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestTaskShowPrintsUncountedAttempts(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	tsuAppend(t, root, "attempt-uncounted", store.AttemptUncountedData{Attempt: 2, Reason: "the gate was flaky"})
	tsuAppend(t, root, "attempt-uncounted", store.AttemptUncountedData{Attempt: 3, Reason: "the agent was rate limited"})

	r := run(t, root, nil, "task", "show", "g1/a")
	want := []string{
		"  attempt 2 not counted toward max_attempts: the gate was flaky",
		"  attempt 3 not counted toward max_attempts: the agent was rate limited",
	}
	if r.code != ExitOK || strings.Join(tsuNoteLines(r.stdout), "\n") != strings.Join(want, "\n") {
		t.Fatalf("task show: %+v\nwant lines:\n%s", r, strings.Join(want, "\n"))
	}
}

func TestTaskShowPrintsSavedPatchOfWorktree(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	tsuAppend(t, root, "worktree-saved", store.WorktreeSavedData{
		Attempt: 4,
		Reason:  "attempt ended",
		Patch:   "/tmp/saved/g1-a-4.patch",
		Files:   []string{"a.txt", "b/c.txt"},
		Head:    "abc123",
	})
	tsuAppend(t, root, "worktree-saved", store.WorktreeSavedData{
		Attempt: 5,
		Reason:  "attempt ended",
		Patch:   "/tmp/saved/g1-a-5.patch",
		Files:   []string{"d.txt"},
		Head:    "def456",
	})

	r := run(t, root, nil, "task", "show", "g1/a")
	want := []string{
		"  attempt 4 ended with uncommitted changes, saved to /tmp/saved/g1-a-4.patch (2 file(s))",
		"  attempt 5 ended with uncommitted changes, saved to /tmp/saved/g1-a-5.patch (1 file(s))",
	}
	if r.code != ExitOK || strings.Join(tsuNoteLines(r.stdout), "\n") != strings.Join(want, "\n") {
		t.Fatalf("task show: %+v\nwant lines:\n%s", r, strings.Join(want, "\n"))
	}
}

func TestTaskShowPrintsNoNotesWithoutTheseEvents(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)

	r := run(t, root, nil, "task", "show", "g1/a")
	if r.code != ExitOK {
		t.Fatalf("task show: %+v", r)
	}
	if lines := tsuNoteLines(r.stdout); len(lines) != 0 {
		t.Fatalf("task show printed attempt notes without any such event: %q", lines)
	}
}

func TestTaskShowJSONOmitsUncountedAndSavedNotes(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	tsuAppend(t, root, "attempt-uncounted", store.AttemptUncountedData{Attempt: 2, Reason: "the gate was flaky"})
	tsuAppend(t, root, "worktree-saved", store.WorktreeSavedData{Attempt: 2, Patch: "/tmp/saved/g1-a-2.patch", Files: []string{"a.txt"}})

	r := run(t, root, nil, "task", "show", "g1/a", "--json")
	if r.code != ExitOK {
		t.Fatalf("task show --json: %+v", r)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("task show --json is not one JSON document: %v\n%s", err, r.stdout)
	}
	if strings.Contains(r.stdout, "not counted toward") || strings.Contains(r.stdout, "saved to /tmp") {
		t.Fatalf("task show --json printed the human notes:\n%s", r.stdout)
	}
}
