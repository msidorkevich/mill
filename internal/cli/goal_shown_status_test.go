package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// gssApproved returns a repository with goal g1 approved and its tasks g1/a and g1/b.
func gssApproved(t *testing.T) (string, *store.Store) {
	t.Helper()
	root := planRepo(t)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, validPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root, wrdStore(t, root)
}

// gssListRow returns the fields of the goal list row of g1.
func gssListRow(t *testing.T, root string) []string {
	t.Helper()
	r := run(t, root, nil, "goal", "list")
	if r.code != ExitOK {
		t.Fatalf("goal list: %+v", r)
	}
	for _, l := range strings.Split(r.stdout, "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == "g1" {
			return f
		}
	}
	t.Fatalf("goal list has no g1:\n%s", r.stdout)
	return nil
}

// gssJSON returns status and reason of g1 from goal show --json.
func gssJSON(t *testing.T, root string) (status, reason string) {
	t.Helper()
	r := run(t, root, nil, "goal", "show", "g1", "--json")
	if r.code != ExitOK {
		t.Fatalf("goal show --json: %+v", r)
	}
	var doc struct {
		Goal struct{ Status, Reason string }
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("decode: %v\n%s", err, r.stdout)
	}
	return doc.Goal.Status, doc.Goal.Reason
}

func TestGoalShownStatusLiveClaimShowsRunning(t *testing.T) {
	t.Parallel()
	root, s := gssApproved(t)
	c := store.Claimer{Owner: "gss", PID: os.Getpid(), Executable: os.Args[0]}
	if err := s.ClaimTasks(context.Background(), c, []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	if f := gssListRow(t, root); f[1] != "running" {
		t.Errorf("goal list status = %q, want running", f[1])
	}
	if r := run(t, root, nil, "goal", "show", "g1"); !strings.Contains(r.stdout, "  status    running\n") {
		t.Errorf("goal show lacks running status:\n%s", r.stdout)
	}
	if st, _ := gssJSON(t, root); st != "running" {
		t.Errorf("--json status = %q, want running", st)
	}
}

func TestGoalShownStatusServedByRunLockShowsRunning(t *testing.T) {
	t.Parallel()
	root, _ := gssApproved(t)
	holdScopedRunLock(t, root, runlock.Scope{Goal: "g1"})
	if f := gssListRow(t, root); f[1] != "running" {
		t.Errorf("goal list status = %q, want running", f[1])
	}
}

func TestGoalShownStatusBlockedWithoutBlockedTaskShowsApproved(t *testing.T) {
	t.Parallel()
	root, s := gssApproved(t)
	if err := s.SetGoalStatus(context.Background(), "g1", store.GoalBlocked, "old reason"); err != nil {
		t.Fatal(err)
	}
	if f := gssListRow(t, root); f[1] != "approved" {
		t.Errorf("goal list status = %q, want approved", f[1])
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if !strings.Contains(r.stdout, "  status    approved\n") || strings.Contains(r.stdout, "old reason") {
		t.Errorf("goal show:\n%s", r.stdout)
	}
	if st, rs := gssJSON(t, root); st != "approved" || rs != "" {
		t.Errorf("--json = %q, %q, want approved with no reason", st, rs)
	}
}

func TestGoalShownStatusBlockedTaskShowsBlockedWithReason(t *testing.T) {
	t.Parallel()
	root, s := gssApproved(t)
	storetest.SetStatus(t, s, "g1/a", store.TaskBlocked)
	if f := gssListRow(t, root); f[1] != "blocked" {
		t.Errorf("goal list status = %q, want blocked", f[1])
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if !strings.Contains(r.stdout, "  status    blocked\n") || !strings.Contains(r.stdout, "  reason    g1/a blocked\n") {
		t.Errorf("goal show:\n%s", r.stdout)
	}
	if st, rs := gssJSON(t, root); st != "blocked" || rs != "g1/a blocked" {
		t.Errorf("--json = %q, %q, want blocked with its reason", st, rs)
	}
}

func TestGoalShownStatusUnreadableRunLockFails(t *testing.T) {
	t.Parallel()
	root, _ := gssApproved(t)
	lock := project.PathsAt(root).RunLock
	if err := os.Symlink(lock, lock); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"goal", "list"}, {"goal", "show", "g1"}, {"goal", "show", "g1", "--json"}} {
		r := run(t, root, nil, args...)
		if r.code != ExitError || !strings.Contains(r.stderr, "run lock") || !strings.Contains(r.stderr, "check who holds") {
			t.Errorf("%v: want an error naming the run lock: %+v", args, r)
		}
	}
}
