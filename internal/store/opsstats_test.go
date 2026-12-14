package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
)

// opsCounts renders a GoalOps row's counts as action=n (or action=null), in OpKinds order.
func opsCounts(g GoalOps) string {
	out := ""
	for _, k := range OpKinds {
		n, ok := g.Counts[k]
		if !ok {
			out += k + "=missing "
			continue
		}
		if n == nil {
			out += k + "=null "
		} else {
			out += fmt.Sprintf("%s=%d ", k, *n)
		}
	}
	return out
}

// wantOps builds the opsCounts string of the given counts; kinds in nulls are null and the
// others not named are 0.
func wantOps(counts map[string]int, nulls ...string) string {
	null := map[string]bool{}
	for _, k := range nulls {
		null[k] = true
	}
	out := ""
	for _, k := range OpKinds {
		if null[k] {
			out += k + "=null "
		} else {
			out += fmt.Sprintf("%s=%d ", k, counts[k])
		}
	}
	return out
}

// legacyKinds are the actions a goal created before ops_recorded has no source for.
var legacyKinds = []string{OpSync, OpRebase, OpHookRun, OpSendBack, OpReject, OpRunStart, OpWatchStart, OpKilled}

// markLegacy makes goalID a goal created before operator actions were recorded; the store
// API only creates recorded goals.
func markLegacy(t *testing.T, s *Store, goalID string) {
	t.Helper()
	if _, err := s.DB().Exec(`UPDATE goals SET ops_recorded = 0 WHERE id = ?`, goalID); err != nil {
		t.Fatal(err)
	}
}

// retryTasks puts the given tasks back to pending with the retry reason, the way a retry does.
func retryTasks(t *testing.T, s *Store, goalID string, locals ...string) {
	t.Helper()
	for _, l := range locals {
		addTaskSetStatus(t, s, TaskID(goalID, l), TaskBlocked)
	}
	ids, err := s.ResetGoalTasks(context.Background(), goalID, []string{TaskBlocked}, "", opReasonRetry)
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != len(locals) {
		t.Fatalf("reset %v, want %d tasks", ids, len(locals))
	}
}

func TestGoalOpsCountsEachKindOnce(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g1 := depsGoal(t, s)
	g2, err := s.CreateGoal(ctx, "draft", nil)
	if err != nil {
		t.Fatal(err)
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}

	// Edit, add and drop come from their own events; an operator-action naming the same
	// action is not counted again.
	upd := spec("b")
	upd.Spec = "new body"
	must(s.UpdateGoalTaskSpec(ctx, TaskID(g1, "b"), upd))
	must(s.RecordOperatorAction(ctx, g1, OpEdit, OpOriginCLI, TaskID(g1, "b"), ""))
	if _, err := s.AddGoalTask(ctx, g1, addTaskSpec("e"), "make check", plan.Toolchain{}); err != nil {
		t.Fatal(err)
	}
	must(s.RecordOperatorAction(ctx, g1, OpAddTask, OpOriginCLI, TaskID(g1, "e"), ""))
	must(s.DropTask(ctx, TaskID(g1, "d"), "not needed"))
	must(s.RecordOperatorAction(ctx, g1, OpDrop, OpOriginCLI, TaskID(g1, "d"), ""))
	// Every other action comes from operator-action events.
	must(s.RecordOperatorAction(ctx, g1, OpSync, OpOriginCLI, "", ""))
	must(s.RecordOperatorAction(ctx, g1, OpRetry, OpOriginDashboard, TaskID(g1, "a"), ""))
	must(s.RecordOperatorAction(ctx, g1, OpRetry, OpOriginCLI, "", ""))
	must(s.RecordOperatorAction(ctx, g1, OpRebase, OpOriginCLI, "", ""))
	// A recorded goal's retries come only from operator-action events, not task-status.
	retryTasks(t, s, g1, "a", "b")

	must(s.UpdateGoalPlan(ctx, g2.ID, json.RawMessage(`{"goal":"draft"}`)))
	must(s.UpdateGoalPlan(ctx, g2.ID, json.RawMessage(`{"goal":"draft 2"}`)))
	must(s.RecordOperatorAction(ctx, g2.ID, OpPlanEdit, OpOriginCLI, "", ""))

	// A spec update of a task without a goal belongs to no goal.
	must(s.CreateTask(ctx, spec("solo")))
	must(s.UpdateTaskSpec(ctx, spec("solo")))

	// Goals g3..g10, so that g10 sorts after g2 by number, not as a string.
	for i := 3; i <= 10; i++ {
		if _, err := s.CreateGoal(ctx, "more", nil); err != nil {
			t.Fatal(err)
		}
	}

	rows, total, err := s.GoalOps(ctx)
	if err != nil {
		t.Fatalf("GoalOps: %v", err)
	}
	var order []string
	for _, r := range rows {
		order = append(order, r.Goal)
	}
	if want := []string{"g1", "g2", "g3", "g4", "g5", "g6", "g7", "g8", "g9", "g10"}; !reflect.DeepEqual(order, want) {
		t.Fatalf("goal order = %v, want %v", order, want)
	}
	w1 := map[string]int{OpEdit: 1, OpAddTask: 1, OpDrop: 1, OpSync: 1, OpRetry: 2, OpRebase: 1}
	if got, want := opsCounts(rows[0]), wantOps(w1); got != want || rows[0].Total != 7 || !rows[0].Recorded {
		t.Fatalf("g1 = %s total %d recorded %v\nwant %s total 7 recorded true", got, rows[0].Total, rows[0].Recorded, want)
	}
	w2 := map[string]int{OpPlanEdit: 2}
	if got, want := opsCounts(rows[1]), wantOps(w2); got != want || rows[1].Total != 2 {
		t.Fatalf("g2 = %s total %d\nwant %s total 2", got, rows[1].Total, want)
	}
	if got, want := opsCounts(rows[9]), wantOps(nil); got != want || rows[9].Total != 0 {
		t.Fatalf("g10 = %s total %d, want %s total 0", got, rows[9].Total, want)
	}
	wt := map[string]int{OpEdit: 1, OpAddTask: 1, OpDrop: 1, OpSync: 1, OpRetry: 2, OpRebase: 1, OpPlanEdit: 2}
	if got, want := opsCounts(total), wantOps(wt); got != want || total.Goal != "total" || total.Total != 9 {
		t.Fatalf("total %q = %s total %d\nwant %s total 9", total.Goal, got, total.Total, want)
	}
}

func TestGoalOpsLegacyGoalMarksUnrecordedKinds(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g1 := depsGoal(t, s)
	upd := spec("b")
	upd.Spec = "new body"
	if err := s.UpdateGoalTaskSpec(ctx, TaskID(g1, "b"), upd); err != nil {
		t.Fatal(err)
	}
	if err := s.DropTask(ctx, TaskID(g1, "d"), "not needed"); err != nil {
		t.Fatal(err)
	}
	// A legacy goal counts no operator-action events, even one that exists.
	if err := s.RecordOperatorAction(ctx, g1, OpSync, OpOriginCLI, "", ""); err != nil {
		t.Fatal(err)
	}
	markLegacy(t, s, g1)

	rows, total, err := s.GoalOps(ctx)
	if err != nil {
		t.Fatalf("GoalOps: %v", err)
	}
	want := wantOps(map[string]int{OpEdit: 1, OpDrop: 1}, legacyKinds...)
	if len(rows) != 1 || rows[0].Recorded || opsCounts(rows[0]) != want || rows[0].Total != 2 {
		t.Fatalf("rows = %+v\ngot  %s\nwant %s total 2 recorded false", rows, opsCounts(rows[0]), want)
	}
	// Only legacy goals: the kinds they cannot know are null in the total too.
	if got := opsCounts(total); got != want || total.Total != 2 {
		t.Fatalf("total = %s total %d, want %s total 2", got, total.Total, want)
	}
	b, err := json.Marshal(rows[0])
	if err != nil {
		t.Fatal(err)
	}
	var j struct {
		Counts map[string]*int `json:"counts"`
		Total  int             `json:"total"`
	}
	if err := json.Unmarshal(b, &j); err != nil {
		t.Fatal(err)
	}
	if v, ok := j.Counts[OpSync]; !ok || v != nil || j.Total != 2 {
		t.Fatalf("JSON = %s: want counts.sync null and total 2", b)
	}

	// A recorded goal makes those kinds known in the total.
	g2, err := s.CreateGoal(ctx, "new", nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOperatorAction(ctx, g2.ID, OpSync, OpOriginCLI, "", ""); err != nil {
		t.Fatal(err)
	}
	_, total, err = s.GoalOps(ctx)
	if err != nil {
		t.Fatalf("GoalOps: %v", err)
	}
	wantTotal := wantOps(map[string]int{OpEdit: 1, OpDrop: 1, OpSync: 1})
	if got := opsCounts(total); got != wantTotal || total.Total != 3 {
		t.Fatalf("total = %s total %d\nwant %s total 3", got, total.Total, wantTotal)
	}
}

func TestGoalOpsLegacyRetryGroupsTaskStatusEvents(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	markLegacy(t, s, g)

	s.now = func() time.Time { return fixed }
	retryTasks(t, s, g, "a", "b", "c")
	// Same second: the same retry.
	s.now = func() time.Time { return fixed.Add(500 * time.Millisecond) }
	retryTasks(t, s, g, "d")
	// A later second: another retry.
	s.now = func() time.Time { return fixed.Add(2 * time.Second) }
	retryTasks(t, s, g, "a")
	// A pending event with another reason is no retry.
	addTaskSetStatus(t, s, TaskID(g, "b"), TaskBlocked)
	if _, err := s.ResetGoalTasks(ctx, g, []string{TaskBlocked}, "", "dependency changed"); err != nil {
		t.Fatal(err)
	}
	// Operator-action retries are not added on top for a legacy goal.
	if err := s.RecordOperatorAction(ctx, g, OpRetry, OpOriginCLI, "", ""); err != nil {
		t.Fatal(err)
	}

	rows, total, err := s.GoalOps(ctx)
	if err != nil {
		t.Fatalf("GoalOps: %v", err)
	}
	want := wantOps(map[string]int{OpRetry: 2}, legacyKinds...)
	if len(rows) != 1 || opsCounts(rows[0]) != want || rows[0].Total != 2 {
		t.Fatalf("rows = %+v\ngot  %s\nwant %s total 2", rows, opsCounts(rows[0]), want)
	}
	if total.Total != 2 || *total.Counts[OpRetry] != 2 {
		t.Fatalf("total = %s total %d, want retry=2 total 2", opsCounts(total), total.Total)
	}
}

func TestGoalOpsListOrdersAndNamesOrigin(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g1 := depsGoal(t, s)
	at := func(sec int) {
		s.now = func() time.Time { return fixed.Add(time.Duration(sec) * time.Second) }
	}
	at(1)
	upd := spec("b")
	upd.Spec = "new body"
	if err := s.UpdateGoalTaskSpec(ctx, TaskID(g1, "b"), upd); err != nil {
		t.Fatal(err)
	}
	at(2)
	if err := s.RecordOperatorAction(ctx, g1, OpSync, OpOriginDashboard, "", "onto master"); err != nil {
		t.Fatal(err)
	}
	at(3)
	if err := s.DropTask(ctx, TaskID(g1, "d"), "not needed"); err != nil {
		t.Fatal(err)
	}

	got, recorded, err := s.GoalOpsList(ctx, g1)
	if err != nil {
		t.Fatalf("GoalOpsList: %v", err)
	}
	want := []OpEntry{
		{At: fixed.Add(1 * time.Second), Action: OpEdit, Origin: OpOriginCLI, Task: TaskID(g1, "b")},
		{At: fixed.Add(2 * time.Second), Action: OpSync, Origin: OpOriginDashboard, Detail: "onto master"},
		{At: fixed.Add(3 * time.Second), Action: OpDrop, Origin: OpOriginCLI, Task: TaskID(g1, "d"), Detail: "not needed"},
	}
	if !recorded || !reflect.DeepEqual(got, want) {
		t.Fatalf("GoalOpsList = %+v, %v\nwant %+v, true", got, recorded, want)
	}

	g2 := depsGoal(t, s)
	markLegacy(t, s, g2)
	at(10)
	retryTasks(t, s, g2, "a", "b")
	at(11)
	retryTasks(t, s, g2, "c")
	got, recorded, err = s.GoalOpsList(ctx, g2)
	if err != nil {
		t.Fatalf("GoalOpsList: %v", err)
	}
	want = []OpEntry{
		{At: fixed.Add(10 * time.Second), Action: OpRetry, Origin: OpOriginNotRecorded, Detail: "2 tasks: " + TaskID(g2, "a") + ", " + TaskID(g2, "b")},
		{At: fixed.Add(11 * time.Second), Action: OpRetry, Origin: OpOriginNotRecorded, Task: TaskID(g2, "c")},
	}
	if recorded || !reflect.DeepEqual(got, want) {
		t.Fatalf("GoalOpsList = %+v, %v\nwant %+v, false", got, recorded, want)
	}

	if _, _, err := s.GoalOpsList(ctx, "g99"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("GoalOpsList(g99) err = %v, want ErrNotFound", err)
	}
}

func TestGoalOpsDoesNotCountAutoOriginRetries(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := newStore(t)
	g := depsGoal(t, s)
	if err := s.RecordOperatorAction(ctx, g, OpRetry, OpOriginAuto, TaskID(g, "a"), "flaky fix landed: g2"); err != nil {
		t.Fatal(err)
	}
	if err := s.RecordOperatorAction(ctx, g, OpRetry, OpOriginCLI, TaskID(g, "b"), ""); err != nil {
		t.Fatal(err)
	}
	rows, total, err := s.GoalOps(ctx)
	if err != nil {
		t.Fatalf("GoalOps: %v", err)
	}
	if len(rows) != 1 || *rows[0].Counts[OpRetry] != 1 || rows[0].Total != 1 || *total.Counts[OpRetry] != 1 || total.Total != 1 {
		t.Fatalf("GoalOps = %s (total %d), totals %s (%d); want the one operator retry counted",
			opsCounts(rows[0]), rows[0].Total, opsCounts(total), total.Total)
	}
	list, _, err := s.GoalOpsList(ctx, g)
	if err != nil {
		t.Fatalf("GoalOpsList: %v", err)
	}
	if len(list) != 1 || list[0].Origin != OpOriginCLI || list[0].Task != TaskID(g, "b") {
		t.Fatalf("GoalOpsList = %+v, want only the operator retry of b", list)
	}
}
