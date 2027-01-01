package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
)

// parCall is what the fake starter was called with.
type parCall struct {
	exe, dir    string
	args        []string
	log, origin string
}

// parEnv is an Env with a fixed clock and a starter that records its calls and returns pid
// 4242, or err.
func parEnv(calls *[]parCall, err error) Env {
	return Env{
		Now: func() time.Time { return time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC) },
		Starter: func(exe, dir string, args []string, log, origin string) (int, error) {
			*calls = append(*calls, parCall{exe, dir, args, log, origin})
			if err != nil {
				return 0, err
			}
			return 4242, nil
		},
	}
}

// parDraft is a repository with the draft goal g1.
func parDraft(t *testing.T) string {
	t.Helper()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, validPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	return root
}

// parWantApproved checks that g1 is approved and has its tasks.
func parWantApproved(t *testing.T, root string) {
	t.Helper()
	s := openTestStore(t, root)
	g, err := s.GetGoal(context.Background(), "g1")
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalApproved {
		t.Errorf("goal g1 status = %s, want %s", g.Status, store.GoalApproved)
	}
	tasks, err := s.GoalTasks(context.Background(), "g1")
	if err != nil {
		t.Fatal(err)
	}
	if len(tasks) != 2 {
		t.Errorf("tasks = %d, want 2", len(tasks))
	}
}

func TestPlanApproveWithFreeRunLockStartsOneRun(t *testing.T) {
	t.Parallel()
	root := parDraft(t)
	var calls []parCall
	r := runEnv(t, root, parEnv(&calls, nil), "plan", "approve", "g1")
	if r.code != ExitOK || len(calls) != 1 {
		t.Fatalf("approve: %+v, starter calls %+v, want exit 0 and one call", r, calls)
	}
	repo, err := project.GitRootContext(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	logPath := filepath.Join(project.PathsAt(repo).Runs, "run-approve-20260304-050607.log")
	want := parCall{exe, repo, []string{"run"}, logPath, store.OpOriginCLI}
	if !reflect.DeepEqual(calls[0], want) {
		t.Errorf("starter call = %+v, want %+v", calls[0], want)
	}
	line := fmt.Sprintf("Started mill run in the background (pid 4242); log: %s. Follow it with mill watch or mill tui.\n", logPath)
	if !strings.Contains(r.stdout, line) || strings.Contains(r.stdout, "Next:") {
		t.Errorf("stdout = %q, want the line %q and no Next: line", r.stdout, line)
	}
	parWantApproved(t, root)
}

func TestPlanApproveWithHeldRunLockStartsNothing(t *testing.T) {
	t.Parallel()
	// Without a Starter a test binary prints what approve prints when it starts no run.
	plain := run(t, parDraft(t), nil, "plan", "approve", "g1")
	for name, scope := range map[string]runlock.Scope{
		"every goal":   {},
		"another goal": {Goal: "g9"},
		"one task":     {Task: "g9/a"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := parDraft(t)
			l, err := runlock.AcquireScoped(project.PathsAt(root).RunLock, scope)
			if err != nil {
				t.Fatal(err)
			}
			defer l.Release()
			var calls []parCall
			r := runEnv(t, root, parEnv(&calls, nil), "plan", "approve", "g1")
			if len(calls) != 0 {
				t.Errorf("starter calls %+v, want none", calls)
			}
			if r != plain || !strings.Contains(r.stdout, "\nNext: `mill run g1`.\n") {
				t.Errorf("approve = %+v, want %+v", r, plain)
			}
		})
	}
}

func TestPlanApproveFailedStartKeepsGoalApproved(t *testing.T) {
	t.Parallel()
	root := parDraft(t)
	var calls []parCall
	r := runEnv(t, root, parEnv(&calls, errors.New("fork refused")), "plan", "approve", "g1")
	if r.code != ExitError || len(calls) != 1 {
		t.Fatalf("approve: %+v, starter calls %+v, want exit %d and one call", r, calls, ExitError)
	}
	for _, want := range []string{"fork refused", "g1 is approved", "`mill run`"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr missing %q: %s", want, r.stderr)
		}
	}
	parWantApproved(t, root)
}

func TestPlanApproveUnreadableRunLockStartsNothing(t *testing.T) {
	t.Parallel()
	root := parDraft(t)
	// A link to itself cannot be opened, so the holder cannot be read.
	lock := project.PathsAt(root).RunLock
	if err := os.Symlink(lock, lock); err != nil {
		t.Fatal(err)
	}
	var calls []parCall
	r := runEnv(t, root, parEnv(&calls, nil), "plan", "approve", "g1")
	if r.code != ExitError || len(calls) != 0 {
		t.Fatalf("approve: %+v, starter calls %+v, want exit %d and none", r, calls, ExitError)
	}
	for _, want := range []string{"run lock", "g1 is approved", "`mill run`"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr missing %q: %s", want, r.stderr)
		}
	}
	parWantApproved(t, root)
}

func TestPlanApproveRefusedStartsNothing(t *testing.T) {
	t.Parallel()
	t.Run("not draft", func(t *testing.T) {
		t.Parallel()
		root := parDraft(t)
		if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
			t.Fatalf("first approve: %+v", r)
		}
		var calls []parCall
		r := runEnv(t, root, parEnv(&calls, nil), "plan", "approve", "g1")
		if r.code != ExitError || len(calls) != 0 || !strings.Contains(r.stderr, "not draft") {
			t.Errorf("approve: %+v, starter calls %+v, want a refusal and no call", r, calls)
		}
	})
	t.Run("invalid stored plan", func(t *testing.T) {
		t.Parallel()
		root := parDraft(t)
		s := openTestStore(t, root)
		if err := s.UpdateGoalPlan(context.Background(), "g1", []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
		var calls []parCall
		r := runEnv(t, root, parEnv(&calls, nil), "plan", "approve", "g1")
		if r.code != ExitError || len(calls) != 0 || !strings.Contains(r.stderr, "is not valid") {
			t.Errorf("approve: %+v, starter calls %+v, want a refusal and no call", r, calls)
		}
	})
}
