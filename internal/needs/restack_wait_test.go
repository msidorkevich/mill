package needs

import (
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// restackWaitItems returns the restack-wait items among items.
func restackWaitItems(items []Item) []Item {
	var out []Item
	for _, it := range items {
		if it.Kind == KindRestackWait {
			out = append(out, it)
		}
	}
	return out
}

func TestNeedsRestackWaitIsInformationalNamingTheParent(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	if err := f.s.SetRestackWait(ctx, "g1/b", "parent g1/a has not moved"); err != nil {
		t.Fatal(err)
	}
	items := f.compute()
	got := restackWaitItems(items)
	if len(got) != 1 {
		t.Fatalf("items = %+v, want one restack-wait item", items)
	}
	it := got[0]
	if it.TaskID != "g1/b" || it.GoalID != "g1" || it.Title != "Task b" || !it.Info || it.Command != "" || it.Key != "" {
		t.Errorf("item = %+v, want informational with no command or key for g1/b", it)
	}
	if want := "waiting to restack: parent g1/a has not moved onto its new base yet"; it.What != want {
		t.Errorf("What = %q, want %q", it.What, want)
	}
	for _, other := range items {
		if other.TaskID == "g1/b" && (other.Kind == KindDecide || other.Kind == KindMerge || other.Command != "") {
			t.Errorf("waiting task g1/b also lists %+v; a waiting task needs nothing from the operator", other)
		}
	}
}

func TestNeedsRestackWaitWithoutParentQuotesTheReason(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.goal([]string{"a"})
	if err := f.s.SetRestackWait(ctx, "g1/a", "waits for the base"); err != nil {
		t.Fatal(err)
	}
	got := restackWaitItems(f.compute())
	if len(got) != 1 || got[0].What != "waiting to restack: waits for the base" || !got[0].Info {
		t.Fatalf("restack-wait items = %+v, want one informational item quoting the reason", got)
	}
}

func TestNeedsRestackWaitGoesAwayWhenCleared(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	if err := f.s.SetRestackWait(ctx, "g1/b", "parent g1/a has not moved"); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ClearRestackWait(ctx, "g1/b"); err != nil {
		t.Fatal(err)
	}
	if got := restackWaitItems(f.compute()); len(got) != 0 {
		t.Fatalf("restack-wait items = %+v after the wait cleared, want none", got)
	}
	tk, err := f.s.GetTask(ctx, "g1/b")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskPending {
		t.Errorf("g1/b is %s, want pending", tk.Status)
	}
}

func TestNeedsRestackWaitSaysTheParentLanded(t *testing.T) {
	t.Parallel()
	ctx := t.Context()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b", "a"})
	if err := f.s.SetRestackWait(ctx, "g1/b", "parent g1/a has not moved"); err != nil {
		t.Fatal(err)
	}
	f.status("g1/a", store.TaskLanded)
	got := restackWaitItems(f.compute())
	if len(got) != 1 || got[0].What != "waiting to restack: parent g1/a has landed; the next pass restacks it" {
		t.Fatalf("restack-wait items = %+v, want one item saying g1/a landed", got)
	}
}

// approvedRestackWait is a fixture whose approved task g1/c, which depends on g1/a and g1/b,
// waits to restack.
func approvedRestackWait(t *testing.T) *fixture {
	t.Helper()
	f := newFixture(t)
	f.goal([]string{"a"}, []string{"b"}, []string{"c", "a", "b"})
	f.status("g1/c", store.TaskVerified)
	f.approve("g1/c")
	if err := f.s.SetRestackWait(f.ctx, "g1/c", "waiting to restack: parent g1/a has not moved onto its new base yet (conflict)"); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fixture) wantRestackWhat(want string) {
	f.t.Helper()
	got := restackWaitItems(f.compute())
	if len(got) != 1 || got[0].What != want {
		f.t.Fatalf("restack-wait items = %+v, want one with What %q", got, want)
	}
}

func TestNeedsRestackWaitOfGatedApprovedTaskNamesTheUnlandedParent(t *testing.T) {
	t.Parallel()
	f := approvedRestackWait(t)
	if _, err := f.s.AppendEvent(f.ctx, "task-gate", "g1", "g1/c", struct{}{}); err != nil {
		t.Fatal(err)
	}
	f.wantRestackWhat("waiting to restack: parent g1/a has not moved onto its new base yet")
	f.status("g1/a", store.TaskLanded)
	f.wantRestackWhat("waiting to restack: parent g1/b has not moved onto its new base yet")
	f.status("g1/b", store.TaskLanded)
	f.wantRestackWhat("waiting to restack: parent g1/a has landed; the next pass restacks it")
}

func TestNeedsRestackWaitBesideAnApprovalWaitKeepsItsText(t *testing.T) {
	t.Parallel()
	for name, wait := range map[string]store.Wait{
		"publish":         {Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g1/b"}},
		"moved onto base": {Kind: store.WaitParent, For: store.WaitForRestack, Base: "main", Tasks: []string{"g1/b"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := approvedRestackWait(t)
			if _, err := f.s.RecordApprovalWait(f.ctx, "g1/c", 1, wait); err != nil {
				t.Fatal(err)
			}
			f.wantRestackWhat("waiting to restack: parent g1/a has not moved onto its new base yet")
		})
	}
}

func TestNeedsRestackWaitIgnoresADeadApprovalWait(t *testing.T) {
	t.Parallel()
	f := approvedRestackWait(t)
	wait := store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g1/b"}}
	if _, err := f.s.RecordApprovalWait(f.ctx, "g1/c", 1, wait); err != nil {
		t.Fatal(err)
	}
	f.status("g1/b", store.TaskLanded)
	f.wantRestackWhat("waiting to restack: parent g1/a has not moved onto its new base yet")
}

func TestNeedsRestackWaitThatNothingEndsIsItsDeadText(t *testing.T) {
	t.Parallel()
	f := approvedRestackWait(t)
	wait := store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Tasks: []string{"g1/b"}}
	if _, err := f.s.RecordApprovalWait(f.ctx, "g1/c", 1, wait); err != nil {
		t.Fatal(err)
	}
	f.status("g1/b", store.TaskLanded)
	f.wantRestackWhat("waits for a restack onto g1/b, but it landed")
}
