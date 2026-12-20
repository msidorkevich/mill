package syncer

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// flakyGateMarker sets a gate that fails while the returned marker file is missing and creates
// it, and logs each run to the second returned file.
func flakyGateMarker(t *testing.T, o *Options) (marker, runs string) {
	t.Helper()
	dir := t.TempDir()
	marker, runs = filepath.Join(dir, "marker"), filepath.Join(dir, "runs")
	o.Cfg.GateRerun = true
	o.Cfg.CheckCmd = fmt.Sprintf("echo x >> %q; [ -f %q ] || { touch %q; exit 1; }", runs, marker, marker)
	return marker, runs
}

func flakyGateRuns(t *testing.T, runs string) int {
	t.Helper()
	b, err := os.ReadFile(runs)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return bytes.Count(b, []byte("x"))
}

func TestSyncFlakyGateHoldsTheRestackedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	o := stackedGoal(t, false)
	out := &bytes.Buffer{}
	o.Out = out
	marker, runs := flakyGateMarker(t, &o)
	o.Cfg.AutoApproveFlakyFix = false // the fix goal stays a draft
	if err := o.Store.ApproveTask(ctx, "g1/b", 1); err != nil {
		t.Fatal(err)
	}
	sync := func(status string, gates int) Result {
		t.Helper()
		res, err := Sync(ctx, o)
		if err != nil {
			t.Fatal(err)
		}
		tk, err := o.Store.GetTask(ctx, "g1/b")
		if err != nil || tk.Status != status || !tk.Approved || tk.ApprovedAttempt != 1 {
			t.Fatalf("g1/b = %+v, %v; want it %s and approved\n%s", tk, err, status, out)
		}
		br, err := o.Store.GetBranch(ctx, "g1/b")
		if err != nil || br.FlakyAtHead() != (status == store.TaskBlocked) || (br.GateSHA == br.HeadSHA) != (status == store.TaskVerified) {
			t.Fatalf("branch = %+v, %v for a %s task", br, err, status)
		}
		if status == store.TaskBlocked && (tk.RestackBlockedFrom != store.TaskVerified || !strings.Contains(tk.Reason, "its fix is proposed as g2; merge it and mill retries this task when it lands")) {
			t.Fatalf("g1/b is blocked from %q: %s", tk.RestackBlockedFrom, tk.Reason)
		}
		if n := flakyGateRuns(t, runs); n != gates {
			t.Fatalf("the gate ran %d times, want %d\n%s", n, gates, out)
		}
		return res
	}
	moveParent := func(name string) {
		t.Helper()
		a, err := o.Store.GetBranch(ctx, "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		a.HeadSHA = writeCommit(t, a.Worktree, name, "move a")
		a.GateSHA = a.HeadSHA
		if err := o.Store.SetBranchHead(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	if res := sync(store.TaskBlocked, 2); len(res.Blocked) != 1 || res.Blocked[0].TaskID != "g1/b" {
		t.Errorf("blocked = %+v, want g1/b", res.Blocked)
	}
	for range 2 {
		sync(store.TaskBlocked, 2)
	}
	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	moveParent("a3.txt")
	sync(store.TaskBlocked, 4)
	sync(store.TaskBlocked, 4)
	moveParent("a4.txt")
	sync(store.TaskVerified, 5)
	goals, err := o.Store.ListGoals(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(goals) != 2 || goals[1].Status != store.GoalDraft {
		t.Fatalf("goals = %+v, want g1 and one draft", goals)
	}
	if n := strings.Count(out.String(), "created goal g2 (draft)"); n != 1 {
		t.Errorf("output names the new goal %d times, want once:\n%s", n, out)
	}
}

func TestSyncFlakyGateIsNotLeftForTheFixer(t *testing.T) {
	t.Parallel()
	o := stackedGoal(t, true)
	flakyGateMarker(t, &o)
	res, err := Sync(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.GateRed) != 0 || len(res.Blocked) != 1 {
		t.Errorf("result = %+v, want g1/b held", res)
	}
}
