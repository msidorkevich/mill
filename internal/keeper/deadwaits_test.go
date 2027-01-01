package keeper

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// kdwDeadText is how the wait of kdwSetDead reads once it is dead.
const kdwDeadText = "waits for a re-gate, but no gate is queued"

// kdwSetup returns an env whose goal has a pending task g1/b that waits for a re-gate nothing
// queued.
func kdwSetup(t *testing.T) (*env, string) {
	t.Helper()
	e := setupWith(t, "true", runner.Script{}, taskspec.Spec{ID: "b", Title: "Task b", Kind: "implement", Spec: "add b",
		Acceptance: []string{"b exists"}, Owns: []string{}, Size: "S"})
	id := "g1/b"
	kdwSetDead(t, e, id)
	return e, id
}

func kdwSetDead(t *testing.T, e *env, id string) {
	t.Helper()
	if err := e.o.Store.SetWait(context.Background(), id, store.Wait{Kind: store.WaitCommand, For: store.CommandGate}); err != nil {
		t.Fatal(err)
	}
}

// kdwEvents returns the data of the dead-wait events of task id.
func kdwEvents(t *testing.T, e *env, id string) []store.DeadWaitData {
	t.Helper()
	evs, err := e.o.Store.TaskEvents(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.DeadWaitData
	for _, ev := range evs {
		if ev.Kind != "dead-wait" {
			continue
		}
		var d store.DeadWaitData
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func kdwLines(e *env, id string) int {
	return strings.Count(e.out.String(), id+": "+kdwDeadText+"\n")
}

func TestPassRecordsDeadWaitOnce(t *testing.T) {
	t.Parallel()
	e, id := kdwSetup(t)

	for pass := 1; pass <= 2; pass++ {
		e.pass(t)
		evs := kdwEvents(t, e, id)
		if len(evs) != 1 || evs[0].Text != kdwDeadText || evs[0].Why != "no gate is queued" {
			t.Fatalf("pass %d: dead-wait events = %+v, want one with text %q\n%s", pass, evs, kdwDeadText, e.out)
		}
		if n := kdwLines(e, id); n != 1 {
			t.Fatalf("pass %d: %d log lines, want 1\n%s", pass, n, e.out)
		}
	}
}

func TestPassRecordsDeadWaitWithoutChangingTaskBranchOrCommands(t *testing.T) {
	t.Parallel()
	e, id := kdwSetup(t)
	ctx := context.Background()
	state := func() (store.Task, store.Branch, int) {
		t.Helper()
		task, err := e.o.Store.GetTask(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		br, err := e.o.Store.GetBranch(ctx, taskID)
		if err != nil {
			t.Fatal(err)
		}
		q, err := e.o.Store.CommandQueue(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return task, br, len(q)
	}
	task, br, queued := state()

	e.pass(t)
	if len(kdwEvents(t, e, id)) != 1 {
		t.Fatalf("no dead wait recorded\n%s", e.out)
	}
	gotTask, gotBr, gotQueued := state()
	if !reflect.DeepEqual(gotTask, task) || !reflect.DeepEqual(gotBr, br) || gotQueued != queued {
		t.Fatalf("task %+v -> %+v\nbranch %+v -> %+v\ncommands %d -> %d", task, gotTask, br, gotBr, queued, gotQueued)
	}
}

func TestPassRecordsDeadWaitOnlyOfItsGoal(t *testing.T) {
	t.Parallel()
	e, id := kdwSetup(t)
	ctx := context.Background()
	pl := plan.Plan{Goal: "other", Tasks: []taskspec.Spec{{ID: "a", Title: "Other a", Kind: "implement", Spec: "add d",
		Acceptance: []string{"d exists"}, Owns: []string{}, Size: "S"}}}
	raw, err := json.Marshal(pl)
	if err != nil {
		t.Fatal(err)
	}
	g, err := e.o.Store.CreateGoal(ctx, "other", raw)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.o.Store.ApproveGoal(ctx, g.ID, pl); err != nil {
		t.Fatal(err)
	}
	other := g.ID + "/a"
	kdwSetDead(t, e, other)

	e.o.Goal = g.ID
	e.pass(t)
	if got, out := kdwEvents(t, e, other), kdwEvents(t, e, id); len(got) != 1 || len(out) != 0 {
		t.Fatalf("goal %s: events of %s = %+v, of %s = %+v; want only the former\n%s", g.ID, other, got, id, out, e.out)
	}
}

func TestPassRecordsDeadWaitNotForOneItAnswers(t *testing.T) {
	t.Parallel()
	r := rdwOutOfDate(t)
	rdwQueueGate(t, r)
	r.runGates(t)
	kdwSetDead(t, r.env, taskID)
	published := kpsBranch(t, r.env).PublishedSHA
	// Within the CI start grace of the re-publish, which the store stamps at time 0.
	r.o.Now = func() time.Time { return time.Unix(60, 0) }

	r.pass(t)
	if got := kpsBranch(t, r.env).PublishedSHA; got == published {
		t.Fatalf("fixture: the gated head was not re-published\n%s", r.out)
	}
	if evs := kdwEvents(t, r.env, taskID); len(evs) != 0 {
		t.Fatalf("dead-wait events = %+v, want none\n%s", evs, r.out)
	}
}
