package approvalq

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestNeedsMoveReturnsBaseOfStillBasedOnRefusals(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"landed parent, branch on parent", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "main"},
			Msg:  "task g/b is stacked on g/a, which has landed, but its branch is still based on mill/g/a; run `mill sync` to move it onto main first"},
			"main"},
		{"landed parent through an empty task", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "trunk"},
			Msg:  "g/a has landed, but task g/c is stacked on it through g/b, which has no net change and lands next, and its branch is still based on that task's; run `mill sync` to move it onto trunk first"},
			"trunk"},
		{"wrapped", fmt.Errorf("publish: %w", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Base: "main"},
			Msg:  "task g/b is stacked on g/a, which has landed, but its branch is still based on mill/g/a; run `mill sync` to move it onto main first"}),
			"main"},
	}
	for _, c := range cases {
		got, ok := NeedsMove(c.err)
		if !ok || got != c.want {
			t.Errorf("%s: NeedsMove = %q, %v; want %q, true", c.name, got, ok, c.want)
		}
	}
}

func TestNeedsMoveRefusesEveryOtherWaitingReason(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name string
		err  error
	}{
		{"parent must land", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, which is published; it publishes once g/a has landed"}},
		{"parent unpublished", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForPublish, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, which is verified; publish it first with `mill review approve g/a`"}},
		{"parent has unpublished changes", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForPublishChanges, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, which has changes at 1234567 that are not published (published 7654321); publish the parent first with `mill review approve g/a`"}},
		{"restack", &publish.RefusedError{Rule: ruleParent, Parent: "g/a", Restack: true,
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Tasks: []string{"g/a"}},
			Msg:  "task g/b is stacked on g/a, but its branch mill/g/b does not hold the parent's head 1234567 (the parent moved since); run `mill sync` or `mill keep` so it is restacked"}},
		{"restack parent", &publish.RefusedError{Rule: ruleParent, Parent: "g/a", RestackParent: true,
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForRestack, Tasks: []string{"g/a"}, Ref: "g/a"},
			Msg:  "task g/c is stacked on g/a, whose review branch lacks g/b, which has landed; restack g/a onto main and publish it again"}},
		{"no net change", &publish.RefusedError{Rule: ruleParent, Parent: "g/a",
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/a"}, Detail: store.WaitDetailNoNetChange},
			Msg:  "g/b has no net change against mill/g/a; it lands when g/a lands"}},
		{"fan-in", &publish.RefusedError{Rule: ruleParent,
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/a", "g/b"}},
			Msg:  "fan-in task g/d is stacked on g/c; every other dependency must have landed first, but g/a is published, g/b is verified"}},
		{"fan-in with one dependency not landed", &publish.RefusedError{Rule: ruleParent,
			Wait: store.Wait{Kind: store.WaitParent, For: store.WaitForLand, Tasks: []string{"g/a"}},
			Msg:  "fan-in task g/d is stacked on g/c; every other dependency must have landed first, but g/a is published"}},
		{"other parent refusal", &publish.RefusedError{Rule: ruleParent, Parent: "g/a", Msg: "something else"}},
		{"no parent", &publish.RefusedError{Rule: ruleParent, Msg: "something else"}},
		{"not a refusal", errors.New("boom")},
		{"nil", nil},
	}
	for _, c := range cases {
		if got, ok := NeedsMove(c.err); ok || got != "" {
			t.Errorf("%s: NeedsMove = %q, %v; want \"\", false (reason %q)", c.name, got, ok, WaitingReason(c.err))
		}
	}
}

func TestDrainSetsMoveOntoForTaskOnLandedParentsBranch(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	a, b := e.id("a"), e.id("b")
	// a landed; b's branch is still based on a's.
	storetest.SetStatus(t, e.s, a, store.TaskLanded)
	res := e.drain(t, b)
	if len(res.Published) != 0 || len(res.Waiting) != 1 || res.Waiting[0].TaskID != b {
		t.Fatalf("result = %+v, want b waiting\nlog:\n%s", res, e.out)
	}
	if w := res.Waiting[0]; w.MoveOnto != "main" || w.Reason != "publishes when `mill sync` moves it onto main" {
		t.Errorf("waiting = %+v, want MoveOnto main and the move reason", w)
	}
	if !strings.Contains(e.out.String(), b+": approved, publishes when `mill sync` moves it onto main") {
		t.Errorf("log lacks b's waiting line:\n%s", e.out)
	}
}

func TestDrainLeavesMoveOntoEmptyForOtherWaits(t *testing.T) {
	t.Parallel()
	e := setup(t, "auto")
	res := e.drain(t, e.id("b")) // a is verified, not published
	if len(res.Waiting) != 1 || res.Waiting[0].MoveOnto != "" {
		t.Fatalf("waiting = %+v, want b waiting with no MoveOnto\nlog:\n%s", res.Waiting, e.out)
	}
}
