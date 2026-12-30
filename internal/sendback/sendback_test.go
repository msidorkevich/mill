package sendback

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// newGoalTask opens a store in a temporary directory with one approved goal holding task a,
// moved to status, and returns the store and the task id.
func newGoalTask(t *testing.T, status string) (*store.Store, string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s, err := store.Open(ctx, filepath.Join(dir, "mill.db"), store.Options{
		Now:        func() time.Time { return fixed },
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
		Repo:       store.Repo{Root: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := taskspec.Spec{ID: "a", Title: "Title a", Kind: "implement", Spec: "do it",
		Acceptance: []string{"works"}, Checks: []string{"go test ./x/"}, Owns: []string{"a.go"}, Size: "S"}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{}, Tasks: []taskspec.Spec{spec}}); err != nil {
		t.Fatal(err)
	}
	id := store.TaskID(g.ID, "a")
	storetest.SetStatus(t, s, id, status)
	return s, id
}

func eventsOfKind(t *testing.T, s *store.Store, id, kind string) []json.RawMessage {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []json.RawMessage
	for _, e := range evs {
		if e.Kind == kind {
			out = append(out, e.Data)
		}
	}
	return out
}

func TestSendWithCommentsRecordsOneFindingPerConfirmedComment(t *testing.T) {
	ctx := context.Background()
	s, id := newGoalTask(t, store.TaskPublished)
	if _, err := s.SyncPRComments(ctx, id, []store.PRCommentInput{
		{ID: "c1", URL: "https://forge/c1", Path: "a.go", Line: 3, Body: "rename x"},
		{ID: "c2", URL: "https://forge/c2", Body: "split this PR", Confirmed: true},
		{ID: "c3", URL: "https://forge/c3", Path: "a.go", Line: 9, Body: "not confirmed"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.ConfirmPRComments(ctx, id, []string{"c1"}, store.OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"add a test"}, Comments: true,
		Origin: store.OpOriginDashboard, Command: "review changes", Out: &out})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !res.Sent || res.Findings != 3 || res.Task.Status != store.TaskPublished {
		t.Fatalf("result = %+v", res)
	}
	if !reflect.DeepEqual(res.SentComments, []string{"c1", "c2"}) && !reflect.DeepEqual(res.SentComments, []string{"c2", "c1"}) {
		t.Fatalf("sent comments = %v, want c1 and c2", res.SentComments)
	}
	got, err := s.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.TaskPending {
		t.Fatalf("status = %s, want pending", got.Status)
	}
	af := eventsOfKind(t, s, id, "attempt-findings")
	if len(af) != 1 {
		t.Fatalf("attempt-findings events = %d, want 1", len(af))
	}
	var data struct {
		Findings []prompt.Finding `json:"findings"`
	}
	if err := json.Unmarshal(af[0], &data); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"add a test":                          SourceOperator,
		"a.go:3: rename x (https://forge/c1)": SourcePRComment,
		"split this PR (https://forge/c2)":    SourcePRComment,
	}
	if len(data.Findings) != len(want) {
		t.Fatalf("findings = %+v, want %v", data.Findings, want)
	}
	for _, f := range data.Findings {
		if want[f.Issue] != f.Source {
			t.Fatalf("unexpected finding %+v; want %v", f, want)
		}
	}
	if out.Len() != 0 {
		t.Fatalf("warnings = %q, want none", out.String())
	}
}

func TestSendWithCommentsRecordsOneSendBackActionWithOrigin(t *testing.T) {
	ctx := context.Background()
	s, id := newGoalTask(t, store.TaskVerified)
	if _, err := s.SyncPRComments(ctx, id, []store.PRCommentInput{
		{ID: "c1", URL: "https://forge/c1", Path: "a.go", Line: 3, Body: "rename x", Confirmed: true},
	}); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"note"}, Comments: true,
		Origin: store.OpOriginDashboard, Command: "review changes", Out: &out}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	acts := eventsOfKind(t, s, id, "operator-action")
	if len(acts) != 1 {
		t.Fatalf("operator-action events = %d, want exactly 1", len(acts))
	}
	var a store.OperatorActionData
	if err := json.Unmarshal(acts[0], &a); err != nil {
		t.Fatal(err)
	}
	if a.Action != store.OpSendBack || a.Origin != store.OpOriginDashboard || a.Task != id {
		t.Fatalf("operator action = %+v, want send_back from dashboard on %s", a, id)
	}
}

func TestSendOnTaskNotReviewableFailsAndChangesNothing(t *testing.T) {
	ctx := context.Background()
	s, id := newGoalTask(t, store.TaskPending)
	if _, err := s.SyncPRComments(ctx, id, []store.PRCommentInput{
		{ID: "c1", Body: "fix", Confirmed: true},
	}); err != nil {
		t.Fatal(err)
	}
	before, err := s.TaskEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, comments := range []bool{false, true} {
		var out bytes.Buffer
		res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"note"}, Comments: comments,
			Origin: store.OpOriginCLI, Command: "review changes", Out: &out})
		want := "task " + id + " is pending: only a verified, published or blocked task can be sent back for changes; see `mill task show " + id + "`"
		if err == nil || err.Error() != want {
			t.Fatalf("Send (comments %v) error = %v, want %q", comments, err, want)
		}
		if res.Sent {
			t.Fatalf("result = %+v, want nothing sent", res)
		}
	}
	after, err := s.TaskEvents(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(after) != len(before) {
		t.Fatalf("events went from %d to %d, want no change", len(before), len(after))
	}
	list, err := s.ListPRComments(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 1 || list[0].State != store.PRCommentConfirmed {
		t.Fatalf("comments = %+v, want c1 still confirmed", list)
	}
}

func TestSendNotesOnlyReopensDoneGoal(t *testing.T) {
	ctx := context.Background()
	s, id := newGoalTask(t, store.TaskVerified)
	goalID, _ := store.SplitTaskID(id)
	if err := s.SetGoalStatus(ctx, goalID, store.GoalDone, "test"); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"one", "two"},
		Origin: store.OpOriginCLI, Command: "review changes", Out: &out})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !res.Sent || res.Findings != 2 || res.ReopenedGoal != goalID || res.GoalWas != store.GoalDone {
		t.Fatalf("result = %+v", res)
	}
	g, err := s.GetGoal(ctx, goalID)
	if err != nil {
		t.Fatal(err)
	}
	if g.Status != store.GoalApproved {
		t.Fatalf("goal status = %s, want approved", g.Status)
	}
	acts := eventsOfKind(t, s, id, "operator-action")
	if len(acts) != 1 || !strings.Contains(string(acts[0]), `"origin":"cli"`) {
		t.Fatalf("operator-action events = %s, want one from cli", acts)
	}
}

func TestSendSaysWhetherTheRunningSchedulerTakesTheTaskUp(t *testing.T) {
	ctx := context.Background()
	pid := os.Getpid()
	cases := []struct {
		name  string
		scope *runlock.Scope // nil: no scheduler holds the lock
		want  func(goal, id string) string
	}{
		{"no scheduler", nil, func(g, _ string) string { return "Next: `mill run " + g + "`." }},
		{"every goal", &runlock.Scope{}, func(_, id string) string {
			return fmt.Sprintf("Next: the running scheduler (pid %d) takes %s up; follow it with `mill watch`.", pid, id)
		}},
		{"its goal", &runlock.Scope{Goal: "GOAL"}, func(_, id string) string {
			return fmt.Sprintf("Next: the running scheduler (pid %d) takes %s up; follow it with `mill watch`.", pid, id)
		}},
		{"another goal", &runlock.Scope{Goal: "other"}, func(g, _ string) string {
			return fmt.Sprintf("Next: `mill run %s` after that scheduler ends (pid %d, running goal other only).", g, pid)
		}},
		{"another task", &runlock.Scope{Task: "other/x"}, func(g, _ string) string {
			return fmt.Sprintf("Next: `mill run %s` after that scheduler ends (pid %d, running task other/x only).", g, pid)
		}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			s, id := newGoalTask(t, store.TaskVerified)
			goal, _ := store.SplitTaskID(id)
			lockPath := filepath.Join(t.TempDir(), "run.lock")
			if c.scope != nil {
				sc := *c.scope
				if sc.Goal == "GOAL" {
					sc.Goal = goal
				}
				l, err := runlock.AcquireScoped(lockPath, sc)
				if err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					if err := l.Release(); err != nil {
						t.Error(err)
					}
				})
			}
			var out bytes.Buffer
			res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"fix it"}, Origin: store.OpOriginCLI,
				Command: "review changes", RunLock: lockPath, Out: &out})
			if err != nil || !res.Sent {
				t.Fatalf("Send: sent=%v err=%v", res.Sent, err)
			}
			if want := c.want(goal, id); res.Next != want {
				t.Errorf("Next = %q, want %q", res.Next, want)
			}
		})
	}
}

func TestSendSendsBackCIRedTask(t *testing.T) {
	ctx := context.Background()
	s, id := newGoalTask(t, store.TaskCIRed)
	var out bytes.Buffer
	res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"fix the build"},
		Origin: store.OpOriginCLI, Command: "review changes", Out: &out})
	if err != nil {
		t.Fatalf("Send: %v", err)
	}
	if !res.Sent || res.Findings != 1 || res.Task.Status != store.TaskCIRed {
		t.Fatalf("result = %+v", res)
	}
	got, err := s.GetTask(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	if got.Status != store.TaskPending {
		t.Fatalf("status = %s, want pending", got.Status)
	}
}

func TestSendBackedBlockedTaskIsPendingWithoutBlockMarkers(t *testing.T) {
	for name, block := range map[string]func(*testing.T, *store.Store, string){
		"plain": func(t *testing.T, s *store.Store, id string) {
			storetest.SetStatus(t, s, id, store.TaskBlocked)
			if err := s.SetBlockClear(context.Background(), id, store.BlockClear{Kind: store.ClearOperator}); err != nil {
				t.Fatal(err)
			}
		},
		"restack": func(t *testing.T, s *store.Store, id string) {
			if err := s.BlockRestack(context.Background(), id, store.TaskVerified, "conflict"); err != nil {
				t.Fatal(err)
			}
		},
		"publish": func(t *testing.T, s *store.Store, id string) {
			if err := s.ApproveTask(context.Background(), id, 1); err != nil {
				t.Fatal(err)
			}
			if err := s.BlockPublishCause(context.Background(), id, 0, "push refused", store.PublishBlockBaseMoved); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			s, id := newGoalTask(t, store.TaskVerified)
			block(t, s, id)
			if b, err := s.GetTask(ctx, id); err != nil || b.Status != store.TaskBlocked {
				t.Fatalf("setup: task = %+v, err %v; want blocked", b, err)
			}
			var out bytes.Buffer
			res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"note"},
				Origin: store.OpOriginCLI, Command: "review changes", Out: &out})
			if err != nil || !res.Sent {
				t.Fatalf("Send = %+v, %v; want sent", res, err)
			}
			got, err := s.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != store.TaskPending || got.RestackBlockedFrom != "" || got.PublishBlocked != 0 ||
				got.PublishBlockCause != "" || got.HeldBy != "" || got.BlockClear != nil {
				t.Fatalf("task = %+v, want pending without block markers", got)
			}
			if n := len(eventsOfKind(t, s, id, "attempt-findings")); n != 1 {
				t.Fatalf("attempt-findings events = %d, want 1", n)
			}
		})
	}
}

func TestSendRefusesTaskOutsideVerifiedAndPublishedStatus(t *testing.T) {
	for _, status := range []string{store.TaskLanded, store.TaskPending, store.TaskRunning, store.TaskFailed} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			s, id := newGoalTask(t, status)
			var out bytes.Buffer
			res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"note"},
				Origin: store.OpOriginCLI, Command: "review changes", Out: &out})
			want := "task " + id + " is " + status + ": only a verified, published or blocked task can be sent back for changes; see `mill task show " + id + "`"
			if status == store.TaskRunning {
				// A running task is busy: Send's claim refuses it before the status check.
				if err == nil {
					t.Fatalf("Send on a running task succeeded, want a refusal")
				}
				if _, err := SendBackable(ctx, s, id); err == nil || err.Error() != want {
					t.Fatalf("SendBackable error = %v, want %q", err, want)
				}
			} else if err == nil || err.Error() != want {
				t.Fatalf("Send error = %v, want %q", err, want)
			}
			got, err := s.GetTask(ctx, id)
			if err != nil {
				t.Fatal(err)
			}
			if res.Sent || got.Status != status {
				t.Fatalf("result = %+v, status = %s, want nothing sent", res, got.Status)
			}
		})
	}
}

// newRejectedPair returns a store whose goal has task a and task b depending on it, both
// verified, after a was rejected: a is held by itself and b by a.
func newRejectedPair(t *testing.T) (s *store.Store, a, b string) {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	fixed := time.Date(2026, 12, 9, 12, 0, 0, 0, time.UTC)
	s, err := store.Open(ctx, filepath.Join(dir, "mill.db"), store.Options{
		Now:        func() time.Time { return fixed },
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil },
		Repo:       store.Repo{Root: dir},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	g, err := s.CreateGoal(ctx, "goal", nil)
	if err != nil {
		t.Fatal(err)
	}
	spec := func(id string, deps ...string) taskspec.Spec {
		return taskspec.Spec{ID: id, Title: "Title " + id, Kind: "implement", Spec: "do it", DependsOn: deps,
			Acceptance: []string{"works"}, Checks: []string{"go test ./x/"}, Owns: []string{id + ".go"}, Size: "S"}
	}
	if err := s.ApproveGoal(ctx, g.ID, plan.Plan{Goal: "goal", Assumptions: []string{},
		Tasks: []taskspec.Spec{spec("a"), spec("b", "a")}}); err != nil {
		t.Fatal(err)
	}
	a, b = store.TaskID(g.ID, "a"), store.TaskID(g.ID, "b")
	storetest.SetStatus(t, s, a, store.TaskVerified)
	storetest.SetStatus(t, s, b, store.TaskVerified)
	if _, err := s.RejectTask(ctx, store.NewClaimer("review reject"), a, "wrong approach"); err != nil {
		t.Fatal(err)
	}
	return s, a, b
}

func TestSendRefusesRejectedAndHeldTasksAndKeepsTheirHolds(t *testing.T) {
	ctx := context.Background()
	s, a, b := newRejectedPair(t)
	for id, want := range map[string]string{
		a: "task " + a + " was rejected: a rejected task is not sent back for changes; reopen it with `mill review reopen " + a + "`",
		b: "task " + b + " is on hold because its dependency " + a + " was rejected: it is not sent back for changes; run `mill review reopen " + a + "` to release it",
	} {
		var out bytes.Buffer
		res, err := Send(ctx, Options{Store: s, TaskID: id, Notes: []string{"note"},
			Origin: store.OpOriginCLI, Command: "review changes", Out: &out})
		if err == nil || err.Error() != want || res.Sent {
			t.Fatalf("Send(%s) = %+v, %v; want refusal %q", id, res, err, want)
		}
		if err := s.RequestChanges(ctx, id, 1, []prompt.Finding{{Source: SourceOperator, Issue: "note"}}, "changes requested"); err == nil {
			t.Fatalf("store RequestChanges(%s) succeeded, want a refusal", id)
		}
	}
	for id, holder := range map[string]string{a: a, b: a} {
		got, err := s.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != store.TaskBlocked || got.HeldBy != holder {
			t.Fatalf("task %s = %s held by %q, want blocked held by %s", id, got.Status, got.HeldBy, holder)
		}
		if n := len(eventsOfKind(t, s, id, "attempt-findings")); n != 0 {
			t.Fatalf("task %s: attempt-findings events = %d, want 0", id, n)
		}
	}
	// The holds stay intact, so reopening the rejected task still releases its dependent.
	released, err := s.ReopenRejected(ctx, a)
	if err != nil {
		t.Fatalf("ReopenRejected: %v", err)
	}
	if len(released) != 1 || released[0] != b {
		t.Fatalf("released = %v, want [%s]", released, b)
	}
	if got, err := s.GetTask(ctx, b); err != nil || got.Status != store.TaskVerified || got.HeldBy != "" {
		t.Fatalf("task %s after reopen = %+v, %v; want verified, not held", b, got, err)
	}
}
