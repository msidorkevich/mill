package sendback

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

func sgfOptions(s *store.Store, id string) Options {
	return Options{
		Store: s, TaskID: id, Origin: store.OpOriginAuto, Command: "keep", Out: io.Discard,
		Findings: []prompt.Finding{{Source: "ci", Issue: "build failed"}},
		Reason:   "CI is red",
	}
}

func sgfTask(t *testing.T, s *store.Store, id string) store.Task {
	t.Helper()
	task, err := s.GetTask(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	return task
}

// sgfUntouched fails when anything of a send-back or its event was recorded.
func sgfUntouched(t *testing.T, s *store.Store, id, status string) {
	t.Helper()
	if task := sgfTask(t, s, id); task.Status != status || task.SentBack {
		t.Errorf("task = %s (sent back %v), want %s untouched", task.Status, task.SentBack, status)
	}
	for _, kind := range []string{"attempt-findings", "ci-sent-back"} {
		if n := len(eventsOfKind(t, s, id, kind)); n != 0 {
			t.Errorf("%d %s events, want none", n, kind)
		}
	}
}

func TestSendGivenFindingsRecordsThemAfterNotesWithReason(t *testing.T) {
	s, id := newGoalTask(t, store.TaskPublished)
	o := sgfOptions(s, id)
	o.Notes = []string{"rename it"}
	res, err := Send(context.Background(), o)
	if err != nil {
		t.Fatal(err)
	}
	if !res.Sent || res.Findings != 2 {
		t.Errorf("result = %+v, want sent with 2 findings", res)
	}
	if task := sgfTask(t, s, id); task.Status != store.TaskPending || !task.SentBack || task.Reason != "CI is red" {
		t.Errorf("task = %s, sent back %v, reason %q", task.Status, task.SentBack, task.Reason)
	}
	evs := eventsOfKind(t, s, id, "attempt-findings")
	if len(evs) != 1 {
		t.Fatalf("%d attempt-findings events, want 1", len(evs))
	}
	var data struct {
		Findings []prompt.Finding `json:"findings"`
	}
	if err := json.Unmarshal(evs[0], &data); err != nil {
		t.Fatal(err)
	}
	f := data.Findings
	if len(f) != 2 || f[0].Source != SourceOperator || f[0].Issue != "rename it" || f[1].Source != "ci" || f[1].Issue != "build failed" {
		t.Errorf("findings = %+v", f)
	}
	if n := len(eventsOfKind(t, s, id, "operator-action")); n != 0 {
		t.Errorf("%d operator actions, want none for origin auto", n)
	}
}

func TestSendGivenFindingsRecordsEventWithSendBack(t *testing.T) {
	s, id := newGoalTask(t, store.TaskVerified)
	o := sgfOptions(s, id)
	o.EventKind, o.EventData = "ci-sent-back", map[string]string{"sha": "abc"}
	if _, err := Send(context.Background(), o); err != nil {
		t.Fatal(err)
	}
	evs := eventsOfKind(t, s, id, "ci-sent-back")
	if len(evs) != 1 || string(evs[0]) != `{"sha":"abc"}` {
		t.Errorf("events = %s", evs)
	}
	if got := sgfTask(t, s, id).Status; got != store.TaskPending {
		t.Errorf("status = %s, want pending", got)
	}
}

func TestSendGivenFindingsRecordsNeitherWhenItCannotSendBack(t *testing.T) {
	for name, c := range map[string]struct {
		status string
		data   any
		change func(*Options)
		want   string
	}{
		"not reviewable":  {status: store.TaskPending, want: "only a verified, published or blocked task"},
		"unwritable data": {status: store.TaskVerified, data: make(chan int), want: "chan int"},
		"with comments": {status: store.TaskVerified, change: func(o *Options) { o.Comments = true },
			want: "cannot be recorded when sending pull request comments"},
	} {
		t.Run(name, func(t *testing.T) {
			s, id := newGoalTask(t, c.status)
			o := sgfOptions(s, id)
			o.EventKind, o.EventData = "ci-sent-back", c.data
			if c.change != nil {
				c.change(&o)
			}
			res, err := Send(context.Background(), o)
			if err == nil || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("err = %v, want %q", err, c.want)
			}
			if res.Sent {
				t.Error("result says sent")
			}
			sgfUntouched(t, s, id, c.status)
		})
	}
}

func TestSendGivenFindingsUnderHeldClaim(t *testing.T) {
	ctx := context.Background()
	s, id := newGoalTask(t, store.TaskVerified)
	held := store.NewClaimer("keep")
	if err := s.ClaimTasks(ctx, held, []string{id}); err != nil {
		t.Fatal(err)
	}

	_, err := Send(ctx, sgfOptions(s, id))
	var busy *store.BusyError
	if !errors.As(err, &busy) {
		t.Fatalf("without Claimer: err = %v, want busy", err)
	}
	sgfUntouched(t, s, id, store.TaskVerified)

	o := sgfOptions(s, id)
	o.Claimer = &held
	if _, err := Send(ctx, o); err != nil {
		t.Fatal(err)
	}
	if got := sgfTask(t, s, id).Status; got != store.TaskPending {
		t.Errorf("status = %s, want pending", got)
	}
	if err := s.ClaimTasks(ctx, store.NewClaimer("other"), []string{id}); !errors.As(err, &busy) {
		t.Errorf("claim after Send: err = %v, want still held", err)
	}
}

func TestSendGivenFindingsReopensFinishedGoal(t *testing.T) {
	for _, status := range []string{store.GoalDone, store.GoalLanded} {
		t.Run(status, func(t *testing.T) {
			ctx := context.Background()
			s, id := newGoalTask(t, store.TaskPublished)
			goalID, _ := store.SplitTaskID(id)
			if err := s.SetGoalStatus(ctx, goalID, status, ""); err != nil {
				t.Fatal(err)
			}
			res, err := Send(ctx, sgfOptions(s, id))
			if err != nil {
				t.Fatal(err)
			}
			if res.ReopenedGoal != goalID || res.GoalWas != status {
				t.Errorf("reopened %q was %q", res.ReopenedGoal, res.GoalWas)
			}
			g, err := s.GetGoal(ctx, goalID)
			if err != nil {
				t.Fatal(err)
			}
			if g.Status != store.GoalApproved {
				t.Errorf("goal = %s, want approved", g.Status)
			}
		})
	}
}
