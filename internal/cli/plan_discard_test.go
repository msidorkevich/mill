package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestPlanDiscardDeletesDraftGoal(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	run(t, root, nil, "plan", "--file", writePlan(t, validPlan))
	r := run(t, root, nil, "plan", "discard", "g1")
	if r.code != ExitOK || strings.TrimSpace(r.stdout) != "discarded draft goal g1" {
		t.Fatalf("discard: %+v", r)
	}
	if _, err := openTestStore(t, root).GetGoal(context.Background(), "g1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("goal g1 after discard: err = %v, want not found", err)
	}
	if l := run(t, root, nil, "goal", "list"); !strings.Contains(l.stdout, "no goals") {
		t.Errorf("goal list after discard:\n%s", l.stdout)
	}
	if u := run(t, root, nil, "plan", "--help"); !strings.Contains(u.stdout, "mill plan discard <goal>") {
		t.Errorf("plan usage lacks discard:\n%s", u.stdout)
	}
	if again := run(t, root, nil, "plan", "discard", "g1"); again.code != ExitError || !strings.Contains(again.stderr, "mill goal list") {
		t.Errorf("discarding a missing goal: %+v", again)
	}
}

func TestPlanDiscardRefusesApprovedGoal(t *testing.T) {
	t.Parallel()
	root := planRepo(t)
	run(t, root, nil, "plan", "--file", writePlan(t, validPlan))
	run(t, root, nil, "plan", "approve", "g1")
	r := run(t, root, nil, "plan", "discard", "g1")
	if r.code != ExitError {
		t.Fatalf("code = %d, want %d: %+v", r.code, ExitError, r)
	}
	for _, want := range []string{"cannot delete goal g1: it is approved", "only a draft goal can be deleted",
		"Only a draft goal with no tasks can be discarded", "mill goal show g1"} {
		if !strings.Contains(r.stderr, want) {
			t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
		}
	}
	if strings.Contains(r.stdout, "discarded") {
		t.Errorf("stdout claims a discard:\n%s", r.stdout)
	}
	g, err := openTestStore(t, root).GetGoal(context.Background(), "g1")
	if err != nil || g.Status != store.GoalApproved {
		t.Errorf("goal g1 after refused discard: %+v, %v", g, err)
	}
}

func TestPlanDiscardRefusesOtherRepoDraft(t *testing.T) {
	t.Parallel()
	shared := sharedStorePath(t)
	rootA := sharedStoreInit(t, shared)
	rootB := sharedStoreInit(t, shared)
	env := Env{StorePath: shared}
	if r := runEnv(t, rootA, env, "plan", "--file", writePlan(t, validPlan)); r.code != ExitOK {
		t.Fatalf("plan in repository A: %+v", r)
	}
	st := func() *store.Store { return sharedStoreOpen(t, shared, store.Repo{Root: rootA}) }

	r := runEnv(t, rootB, env, "plan", "discard", "g1")
	if r.code != ExitError {
		t.Fatalf("discard from repository B: code = %d, want %d: %+v", r.code, ExitError, r)
	}
	want := (&store.OtherRepoError{Kind: "goal", ID: "g1", Root: rootA}).Error()
	if !strings.Contains(r.stderr, want) {
		t.Errorf("stderr lacks %q:\n%s", want, r.stderr)
	}
	if strings.Contains(r.stderr, "Only a draft goal") {
		t.Errorf("stderr gives the draft-only hint for another repository's goal:\n%s", r.stderr)
	}
	if strings.Contains(r.stdout, "discarded") {
		t.Errorf("stdout claims a discard from repository B:\n%s", r.stdout)
	}
	if g, err := st().GetGoal(context.Background(), "g1"); err != nil || g.Status != store.GoalDraft {
		t.Errorf("draft g1 after discard from repository B: %+v, %v; want it kept", g, err)
	}

	if r := runEnv(t, rootA, env, "plan", "discard", "g1"); r.code != ExitOK || strings.TrimSpace(r.stdout) != "discarded draft goal g1" {
		t.Fatalf("discard from repository A: %+v", r)
	}
	if _, err := st().GetGoal(context.Background(), "g1"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("goal g1 after discard from repository A: err = %v, want not found", err)
	}
}

func TestGoalListCountsDroppedTaskAsFinished(t *testing.T) {
	t.Parallel()
	var tasks []string
	for i := 1; i <= 11; i++ {
		tasks = append(tasks, fmt.Sprintf(`{"id": "t%d", "title": "T", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["t%d.go"], "size": "S"}`, i, i))
	}
	root := planRepo(t)
	run(t, root, nil, "plan", "--file", writePlan(t, `{"goal": "Eleven", "tasks": [`+strings.Join(tasks, ",")+`]}`))
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	for i := 1; i <= 10; i++ {
		setStatus(t, root, fmt.Sprintf("g1/t%d", i), store.TaskLanded)
	}
	if err := openTestStore(t, root).DropTask(context.Background(), "g1/t11", "not needed"); err != nil {
		t.Fatal(err)
	}
	if h := run(t, root, nil, "goal", "list"); h.code != ExitOK || !strings.Contains(h.stdout, "11/11") {
		t.Errorf("list:\n%+v", h)
	}
	l := run(t, root, nil, "goal", "list", "--json")
	var ld struct {
		Goals []struct {
			TasksTotal    int `json:"tasks_total"`
			TasksVerified int `json:"tasks_verified"`
			TasksDropped  int `json:"tasks_dropped"`
		}
	}
	if err := json.Unmarshal([]byte(l.stdout), &ld); err != nil {
		t.Fatalf("%v:\n%s", err, l.stdout)
	}
	if len(ld.Goals) != 1 || ld.Goals[0].TasksTotal != 11 || ld.Goals[0].TasksVerified != 11 || ld.Goals[0].TasksDropped != 1 {
		t.Errorf("list doc: %+v", ld)
	}
}
