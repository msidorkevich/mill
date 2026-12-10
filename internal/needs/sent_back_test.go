package needs

import (
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

func TestSentBackTaskIsNotReportedByReasonText(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"})
	// g1/a only carries the reason text: it was never sent back through RequestChanges.
	f.status("g1/a", store.TaskVerified)
	if err := f.s.SetTaskStatus(f.ctx, "g1/a", store.TaskPending, "", "changes requested"); err != nil {
		t.Fatal(err)
	}
	f.sendBack("g1/b")
	var decide []Item
	for _, it := range f.compute() {
		if it.TaskID == "g1/a" {
			t.Errorf("g1/a, pending with the reason text only, is reported: %+v", it)
		}
		if it.Kind == KindDecide {
			decide = append(decide, it)
		}
	}
	want := Item{Kind: KindDecide, GoalID: "g1", TaskID: "g1/b", NoPR: true, Reason: "changes requested",
		Title: "Task b", What: "retry with the findings, or drop", Command: "mill run g1", Key: "r"}
	if len(decide) != 1 || !reflect.DeepEqual(decide[0], want) {
		t.Fatalf("decide items = %+v, want only %+v", decide, want)
	}
}

func TestMergeCheckSendBackIsNotReportedAsSentBack(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.status("g1/a", store.TaskVerified)
	if err := f.s.CheckRequestChanges(f.ctx, "g1/a", 1, []map[string]string{{"issue": "conflicts with g1/b"}},
		"merge check failed against sibling task(s) g1/b"); err != nil {
		t.Fatal(err)
	}
	if tk, err := f.s.GetTask(f.ctx, "g1/a"); err != nil || tk.SentBack {
		t.Fatalf("g1/a = %+v, %v; want not marked sent back", tk, err)
	}
	for _, it := range f.compute() {
		if it.TaskID == "g1/a" {
			t.Errorf("g1/a, sent back by the merge check, is reported: %+v", it)
		}
	}
}
