package pipeline

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
)

// stackRestoredShell edits b/b_test.go in one commit and, when restore is set, restores it
// in a later commit.
func stackRestoredShell(restore bool) string {
	git := `git -c user.name=t -c user.email=t@example.com `
	s := `printf 'package b\n' > b/b_test.go && git add -A && ` + git + `commit -qm edit`
	if restore {
		s += ` && git checkout HEAD~1 -- b/b_test.go && ` + git + `commit -qm restore`
	}
	return s
}

// stackRestoredRun runs g1/a, which edits the files of g1/b (and restores them when restore
// is set) while the sibling conflicts with that edit, and returns the outcome and the files
// of its owns-outside events.
func stackRestoredRun(t *testing.T, restore bool) (*env, Outcome, [][]string) {
	t.Helper()
	e := stackSetup(t, "true", 2, runner.Script{
		runner.RoleImplementer: {
			func() runner.Step {
				s := impl(map[string]string{"a.txt": "a\n"})
				s.Shell = stackRestoredShell(restore)
				return s
			}(),
		},
		runner.RoleVerifier: {verdict("pass")},
	},
		goalTask{id: "a", owns: []string{"a.txt", "a/**"}},
		goalTask{id: "b", owns: []string{"b/**"}},
	)
	stackConflictSibling(t, e, "g1/b", map[string]string{"b/b_test.go": "package b\n\nvar sibling = 1\n"})
	out := e.run(t, "g1/a")
	var files [][]string
	for _, d := range e.events(t, "g1/a", "owns-outside") {
		raw, err := json.Marshal(d["files"])
		if err != nil {
			t.Fatal(err)
		}
		var fs []string
		if err := json.Unmarshal(raw, &fs); err != nil {
			t.Fatal(err)
		}
		files = append(files, fs)
	}
	return e, out, files
}

func TestStackIgnoresSiblingFileRestoredInALaterCommit(t *testing.T) {
	t.Parallel()
	e, out, files := stackRestoredRun(t, true)
	if out.Stacked != "" {
		t.Fatalf("outcome = %+v, want not stacked\n%s", out, e.out)
	}
	if evs := stackEvents(t, e, "g1/a"); len(evs) != 0 {
		t.Fatalf("task-stacked events = %+v", evs)
	}
	if deps := stackConflictDeps(t, e, "g1/a"); len(deps) != 0 {
		t.Fatalf("g1/a depends on %v", deps)
	}
	for _, fs := range files {
		if strings.Contains(strings.Join(fs, ","), "b/") {
			t.Fatalf("owns-outside event names sibling files %v", fs)
		}
	}
}

func TestStackStillStacksOnSiblingFileNotRestored(t *testing.T) {
	t.Parallel()
	e, out, files := stackRestoredRun(t, false)
	if out.Stacked != "g1/b" {
		t.Fatalf("outcome = %+v, want stacked on g1/b\n%s", out, e.out)
	}
	if len(files) != 1 || strings.Join(files[0], ",") != "b/b_test.go" {
		t.Fatalf("owns-outside files = %v", files)
	}
}
