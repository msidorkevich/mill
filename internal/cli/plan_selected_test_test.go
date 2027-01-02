package cli

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// pstTestFile is the Go test file the checks select: internal/pst/pst_test.go.
const pstTestFile = "internal/pst/pst_test.go"

// pstCheck is the check that selects TestPstAlpha from pstTestFile.
const pstCheck = "go test -run TestPstAlpha ./internal/pst/"

// pstWarning is the selected-test warning text for task id, check pstCheck and the test file.
func pstWarning(id string) string {
	return fmt.Sprintf("task %q: check %q runs TestPstAlpha, defined in %s, which the task does not own: add the file to its owns or narrow the check",
		id, pstCheck, pstTestFile)
}

// pstWriteTestFile writes the Go test file that pstCheck selects into the repository at root.
func pstWriteTestFile(t *testing.T, root string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(pstTestFile))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte("package pst\n\nimport \"testing\"\n\nfunc TestPstAlpha(t *testing.T) {}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// pstPlanFile is a one-task plan whose check selects TestPstAlpha and whose owns are owns.
func pstPlanFile(t *testing.T, owns string) string {
	t.Helper()
	return writePlan(t, fmt.Sprintf(`{"goal": "Selected", "tasks": [
  {"id": "a", "title": "A", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": [%q], "owns": %s, "size": "S"}
]}`, pstCheck, owns))
}

// pstTaskFile is a task file for task d of goal g1 whose check selects TestPstAlpha.
func pstTaskFile(t *testing.T, owns string) string {
	t.Helper()
	return writeFile(t, fmt.Sprintf(`{"id": "d", "title": "Task d", "kind": "implement", "spec": "write d.txt",
  "acceptance": ["d.txt exists"], "checks": [%q], "owns": %s, "depends_on": []}`, pstCheck, owns))
}

func TestPlanSelectedTestWarnsWhenCheckSelectsTestOutsideOwns(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	pstWriteTestFile(t, root)
	r := run(t, root, nil, "plan", "--file", pstPlanFile(t, `["a.txt"]`))
	if r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if !strings.Contains(r.stdout, "Created goal g1 (draft): Selected") || !strings.Contains(r.stdout, "warning: "+pstWarning("a")) {
		t.Errorf("plan output lacks the draft goal or the warning:\n%s", r.stdout)
	}
	g, err := openTestStore(t, root).GetGoal(context.Background(), "g1")
	if err != nil || g.Status != store.GoalDraft {
		t.Errorf("g1 = %+v, %v; want a draft goal", g, err)
	}
}

func TestPlanSelectedTestSilentWhenTaskOwnsTestFile(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	pstWriteTestFile(t, root)
	r := run(t, root, nil, "plan", "--file", pstPlanFile(t, `["`+pstTestFile+`"]`))
	if r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if strings.Contains(r.stdout, "TestPstAlpha") {
		t.Errorf("plan warns about a test the task owns:\n%s", r.stdout)
	}
}

func TestPlanSelectedTestShowListsWarningUnderWarnings(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	pstWriteTestFile(t, root)
	if r := run(t, root, nil, "plan", "--file", pstPlanFile(t, `["a.txt"]`)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	r := run(t, root, nil, "plan", "show", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "\nWarnings:\n  - "+pstWarning("a")+"\n") {
		t.Errorf("plan show does not list the warning under Warnings: %+v", r)
	}
}

func TestGoalAddTaskSelectedTestWarnsWhenCheckSelectsTestOutsideOwns(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	pstWriteTestFile(t, root)
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", pstTaskFile(t, `["d.txt"]`))
	if r.code != ExitOK {
		t.Fatalf("add-task: %+v", r)
	}
	if !strings.Contains(r.stdout, "added task g1/d: Task d\n") || !strings.Contains(r.stdout, "warning: "+pstWarning("d")+"\n") {
		t.Errorf("add-task output lacks the added task or the warning:\n%s", r.stdout)
	}
	tk, err := openTestStore(t, root).GetTask(context.Background(), "g1/d")
	if err != nil {
		t.Errorf("g1/d was not added: %v", err)
	} else if tk.Status != store.TaskPending {
		t.Errorf("g1/d = %+v; want a pending task", tk)
	}
}

func TestGoalAddTaskSelectedTestSilentWhenTaskOwnsTestFile(t *testing.T) {
	t.Parallel()
	root := addTaskCLIRepo(t)
	pstWriteTestFile(t, root)
	r := run(t, root, nil, "goal", "add-task", "g1", "--file", pstTaskFile(t, `["d.txt", "`+pstTestFile+`"]`))
	if r.code != ExitOK || !strings.Contains(r.stdout, "added task g1/d: Task d\n") {
		t.Fatalf("add-task: %+v", r)
	}
	if strings.Contains(r.stdout, "TestPstAlpha") {
		t.Errorf("add-task warns about a test the task owns:\n%s", r.stdout)
	}
}
