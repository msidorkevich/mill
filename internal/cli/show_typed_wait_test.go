package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

// cstShown fails t unless goal show prints want for task b of g1, and review and review show
// print it for g1/b, in text and in their JSON waiting field.
func cstShown(t *testing.T, root, want string) {
	t.Helper()
	for _, c := range []struct {
		args []string
		line string
	}{
		{[]string{"goal", "show", "g1"}, "\nb: " + want + "\n"},
		{[]string{"review"}, want},
		{[]string{"review", "show", "g1/b"}, "  waiting   " + want + "\n"},
	} {
		if r := run(t, root, nil, c.args...); r.code != ExitOK || !strings.Contains(r.stdout, c.line) {
			t.Errorf("%v does not print %q: %+v", c.args, c.line, r)
		}
	}
	var list struct {
		Tasks []struct {
			ID      string `json:"id"`
			Waiting string `json:"waiting"`
		} `json:"tasks"`
	}
	cstJSON(t, root, &list, "review", "--json")
	got := map[string]string{}
	for _, x := range list.Tasks {
		got[x.ID] = x.Waiting
	}
	if got["g1/b"] != want {
		t.Errorf("review --json waiting = %q, want %q", got["g1/b"], want)
	}
	var show struct {
		Waiting string `json:"waiting"`
	}
	cstJSON(t, root, &show, "review", "show", "g1/b", "--json")
	if show.Waiting != want {
		t.Errorf("review show --json waiting = %q, want %q", show.Waiting, want)
	}
}

func cstJSON(t *testing.T, root string, doc any, args ...string) {
	t.Helper()
	r := run(t, root, nil, args...)
	if err := json.Unmarshal([]byte(r.stdout), doc); r.code != ExitOK || err != nil {
		t.Fatalf("%v: %v: %+v", args, err, r)
	}
}

func TestCLIShowsDerivedWaitOfApprovedTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, _ := publishedGoal(t)
	s := openTestStore(t, root)
	// g1/c depends on a and b: approving it alone queues it behind both.
	if r := run(t, root, nil, "review", "approve", "g1/c"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	attempts, err := s.MaxAttemptN(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveTask(ctx, "g1/b", attempts); err != nil {
		t.Fatal(err)
	}
	wait := store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g1/a"}}
	if _, err := s.RecordApprovalWait(ctx, "g1/b", attempts, wait); err != nil {
		t.Fatal(err)
	}
	cstShown(t, root, wait.Text())

	storetest.SetStatus(t, s, "g1/a", store.TaskLanded)
	cstShown(t, root, "waits for g1/a to land, but it landed")
}

func TestCLIShowsDerivedWaitOfPendingTask(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := planRepo(t)
	run(t, root, nil, "plan", "--file", writePlan(t, validPlan))
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	before := run(t, root, nil, "goal", "show", "g1")
	if before.code != ExitOK || strings.Contains(before.stdout, "\nb: ") {
		t.Fatalf("goal show of a goal without waits: %+v", before)
	}
	s := openTestStore(t, root)
	wait := store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotGates}
	if err := s.SetWait(ctx, "g1/b", wait); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || !strings.Contains(r.stdout, "\nb: "+wait.Text()+"\n") {
		t.Errorf("goal show does not print %q: %+v", wait.Text(), r)
	}
}
