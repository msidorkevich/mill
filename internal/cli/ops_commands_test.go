package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// opsCmdAction is one operator-action event as the tests compare it.
type opsCmdAction struct {
	Goal   string
	Task   string
	Action string
	Origin string
	Detail string
}

// opsCmdActions returns the operator-action events in the store of root, in order.
func opsCmdActions(t *testing.T, root string) []opsCmdAction {
	t.Helper()
	evs, err := openTestStore(t, root).Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []opsCmdAction
	for _, e := range evs {
		if e.Kind != "operator-action" {
			continue
		}
		var d store.OperatorActionData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatalf("operator-action event %d: %v", e.Seq, err)
		}
		if d.Task != e.TaskID {
			t.Errorf("operator-action event %d: data task %q, event task %q", e.Seq, d.Task, e.TaskID)
		}
		out = append(out, opsCmdAction{Goal: e.GoalID, Task: e.TaskID, Action: d.Action, Origin: d.Origin, Detail: d.Detail})
	}
	return out
}

// opsCmdEnv is an Env whose environment holds only MILL_ORIGIN=origin ("" = unset).
func opsCmdEnv(origin string) Env {
	vars := map[string]string{}
	if origin != "" {
		vars[store.OpOriginEnv] = origin
	}
	return Env{Getenv: fakeGetenv(vars), SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}
}

func opsCmdWant(t *testing.T, root string, want ...opsCmdAction) {
	t.Helper()
	got := opsCmdActions(t, root)
	if len(got) != len(want) {
		t.Fatalf("operator actions = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("operator action %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// opsCmdSyncRepo has a remote and goals g1 and g2 with verified tasks, and goal g3 whose
// tasks are all pending.
func opsCmdSyncRepo(t *testing.T) string {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	for _, g := range []string{"g2", "g3"} {
		if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
			t.Fatalf("plan: %+v", r)
		}
		if r := run(t, root, nil, "plan", "approve", g); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", g, r)
		}
	}
	for _, g := range []string{"g1", "g2"} {
		if r := groupBRun(t, root, "run", g); r.code != ExitOK {
			t.Fatalf("run %s: %+v", g, r)
		}
	}
	addRemote(t, root)
	return root
}

func TestManualSyncRecordsOneInterventionPerGoal(t *testing.T) {
	t.Parallel()
	root := opsCmdSyncRepo(t)

	// The reconcile the keeper shares with the watch records nothing.
	if r := runEnv(t, root, opsCmdEnv(""), "keep"); r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	opsCmdWant(t, root)

	r := runEnv(t, root, opsCmdEnv(""), "sync")
	if r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	if strings.Contains(r.stderr, "not recorded") {
		t.Errorf("sync reported a recording failure: %s", r.stderr)
	}
	opsCmdWant(t, root,
		opsCmdAction{Goal: "g1", Action: store.OpSync, Origin: store.OpOriginCLI},
		opsCmdAction{Goal: "g2", Action: store.OpSync, Origin: store.OpOriginCLI},
	)
}

func TestTaskRebaseRecordsIntervention(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	setStatus(t, root, "g1/a", store.TaskBlocked)

	// A refused rebase records nothing: it fails validation before the work.
	if r := runEnv(t, root, opsCmdEnv(""), "task", "rebase", "g1/b"); r.code != ExitError {
		t.Fatalf("rebase of a verified task: %+v", r)
	}
	opsCmdWant(t, root)

	if r := runEnv(t, root, opsCmdEnv(""), "task", "rebase", "g1/a"); r.code != ExitOK {
		t.Fatalf("rebase: %+v", r)
	}
	opsCmdWant(t, root, opsCmdAction{Goal: "g1", Task: "g1/a", Action: store.OpRebase, Origin: store.OpOriginCLI})
}

func TestHookRunRecordsIntervention(t *testing.T) {
	t.Parallel()
	root, _ := hookRepo(t, "")
	approve(t, root, "g1/a")

	if r := runEnv(t, root, opsCmdEnv(""), "hook", "run", "g1/a", "--event", "update"); r.code != ExitOK {
		t.Fatalf("hook run: %+v", r)
	}
	opsCmdWant(t, root, opsCmdAction{Goal: "g1", Task: "g1/a", Action: store.OpHookRun, Origin: store.OpOriginCLI, Detail: "update"})
}

func TestReviewChangesAndRejectRecordInterventions(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)

	if r := runEnv(t, root, opsCmdEnv(""), "review", "changes", "g1/b", "-m", "rename it"); r.code != ExitOK {
		t.Fatalf("changes: %+v", r)
	}
	if r := runEnv(t, root, opsCmdEnv(""), "review", "reject", "g1/a", "-m", "wrong approach"); r.code != ExitOK {
		t.Fatalf("reject: %+v", r)
	}
	opsCmdWant(t, root,
		opsCmdAction{Goal: "g1", Task: "g1/b", Action: store.OpSendBack, Origin: store.OpOriginCLI},
		opsCmdAction{Goal: "g1", Task: "g1/a", Action: store.OpReject, Origin: store.OpOriginCLI},
	)
}

func TestDashboardOriginIsRecorded(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)

	// An unknown origin counts as cli.
	if r := runEnv(t, root, opsCmdEnv("elsewhere"), "review", "changes", "g1/c", "-m", "more"); r.code != ExitOK {
		t.Fatalf("changes: %+v", r)
	}
	if r := runEnv(t, root, opsCmdEnv(store.OpOriginDashboard), "review", "reject", "g1/b", "-m", "no"); r.code != ExitOK {
		t.Fatalf("reject: %+v", r)
	}
	opsCmdWant(t, root,
		opsCmdAction{Goal: "g1", Task: "g1/c", Action: store.OpSendBack, Origin: store.OpOriginCLI},
		opsCmdAction{Goal: "g1", Task: "g1/b", Action: store.OpReject, Origin: store.OpOriginDashboard},
	)
}

func TestAutoOriginRecordsNothing(t *testing.T) {
	t.Parallel()
	root := opsCmdSyncRepo(t)
	auto := opsCmdEnv(store.OpOriginAuto)

	if r := runEnv(t, root, auto, "sync"); r.code != ExitOK {
		t.Fatalf("sync: %+v", r)
	}
	if r := runEnv(t, root, auto, "review", "changes", "g1/b", "-m", "rename it"); r.code != ExitOK {
		t.Fatalf("changes: %+v", r)
	}
	if r := runEnv(t, root, auto, "review", "reject", "g2/b", "-m", "no"); r.code != ExitOK {
		t.Fatalf("reject: %+v", r)
	}
	setStatus(t, root, "g1/a", store.TaskBlocked)
	if r := runEnv(t, root, auto, "task", "rebase", "g1/a"); r.code != ExitOK {
		t.Fatalf("rebase: %+v", r)
	}
	opsCmdWant(t, root)
}

func TestRecordingFailureIsReportedOnStderr(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	s := openTestStore(t, root)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var errb bytes.Buffer
	env := Env{Stdout: &bytes.Buffer{}, Stderr: &errb, Dir: root, Getenv: fakeGetenv(nil)}

	err := recordOps(context.Background(), env, s, store.OpReject, []string{"g1"}, "g1/a", "")
	if err == nil || !strings.Contains(err.Error(), store.OpReject) || !strings.Contains(err.Error(), "not recorded") {
		t.Errorf("recordOps on a closed store = %v, want an error naming %s and saying it was not recorded", err, store.OpReject)
	}
	recordTaskOps(context.Background(), env, s, "review reject", store.OpReject, "g1/a", "")
	if !strings.Contains(errb.String(), "mill review reject: the reject intervention was not recorded") {
		t.Errorf("stderr = %q, want the recording failure", errb.String())
	}
}
