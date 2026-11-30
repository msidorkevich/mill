package publish

import (
	"context"
	"errors"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/store"
)

func TestRepublishParentRefusalWaitsForTheParent(t *testing.T) {
	t.Parallel()
	o, a, b := stackedFixture(t)
	o.TaskID = b.TaskID

	got := Republish(context.Background(), o, nil)
	if got.Outcome != WaitingForParent || got.Parent != a.TaskID || got.Restack {
		t.Errorf("result = %+v, want waiting for %s without a restack", got, a.TaskID)
	}
	if _, ok := ParentRefusal(got.Err); !ok {
		t.Errorf("err = %v, want the parent refusal", got.Err)
	}
}

func TestRepublishRestackRefusalIsFlagged(t *testing.T) {
	t.Parallel()
	o, a, b := stackedFixture(t)
	ctx := context.Background()
	// a is published with a change b's branch does not hold.
	advance(t, o, a, "more.txt")
	o.TaskID = a.TaskID
	if _, err := Publish(ctx, o); err != nil {
		t.Fatal(err)
	}
	o.TaskID = b.TaskID

	got := Republish(ctx, o, nil)
	if got.Outcome != WaitingForParent || got.Parent != a.TaskID || !got.Restack {
		t.Errorf("result = %+v, want a restack refusal naming %s", got, a.TaskID)
	}
	if !RestackRefusal(got.Err) {
		t.Errorf("err = %v, want the restack refusal", got.Err)
	}
}

func TestRepublishOtherErrorFailsAndKeepsIt(t *testing.T) {
	t.Parallel()
	o, _, _ := fixture(t)
	o.Cfg.Remote = "nowhere"

	got := Republish(context.Background(), o, nil)
	var re *RefusedError
	if got.Outcome != Failed || !errors.As(got.Err, &re) || re.Rule != ruleRemote || got.Parent != "" || got.Restack {
		t.Errorf("result = %+v, want failed with the remote refusal", got)
	}
}

func TestRepublishSuccessReturnsThePublish(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)

	got := Republish(context.Background(), o, nil)
	if got.Outcome != Published || got.Err != nil || got.Result.Ref != "review/t1" {
		t.Fatalf("result = %+v, want published to review/t1", got)
	}
	if sha := git(t, bare, "rev-parse", "refs/heads/review/t1"); sha != got.Result.SHA {
		t.Errorf("remote review/t1 = %s, want %s", sha, got.Result.SHA)
	}
}

func TestRepublishCallsStepOnceAroundPublish(t *testing.T) {
	t.Parallel()
	o, bare, _ := fixture(t)
	ctx := context.Background()
	status := func() string {
		tk, err := o.Store.GetTask(ctx, o.TaskID)
		if err != nil {
			t.Fatal(err)
		}
		return tk.Status
	}
	calls := 0
	step := func(fn func()) {
		calls++
		if _, err := gitx.RevParse(ctx, bare, "refs/heads/review/t1"); err == nil || status() != store.TaskVerified {
			t.Error("published before step ran it")
		}
		fn()
		if status() != store.TaskPublished {
			t.Error("not published by the time step's function returned")
		}
	}

	got := Republish(ctx, o, step)
	if calls != 1 || got.Outcome != Published {
		t.Errorf("step called %d times, result = %+v", calls, got)
	}
}
