package tui

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

const thhWhat = "host does not work: herdr is not running; task starts held since 2026-01-02T03:04:05Z"

func TestHostHoldShowsAsStatusLineBeforeBattery(t *testing.T) {
	t.Parallel()
	for name, items := range map[string][]needs.Item{
		"alone":        {{Kind: needs.KindHost, What: thhWhat, Info: true}},
		"with battery": {tbatItem(), {Kind: needs.KindHost, What: thhWhat, Info: true}},
	} {
		m := tbatModel(t, items)
		lines := dashLines(m)
		if n := len(lines); n < 2 || lines[n-1] != "? help  q quit" {
			t.Fatalf("%s: the help line is not last:\n%s", name, screen(m))
		}
		if got := lines[len(lines)-2]; got != thhWhat {
			t.Errorf("%s: the status line is %q, want %q", name, got, thhWhat)
		}
	}
}

func TestNeedsClearBlockedTaskDetailSaysWhatClearsIt(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seedReview(t))
	sp := spec("m", "z")
	sp.ID = "g1/m"
	show, err := json.Marshal(map[string]any{"schema": "mill/task@1",
		"task": store.Task{Spec: sp, Status: store.TaskBlocked, Reason: "starting point failed", CreatedAt: clock, UpdatedAt: clock,
			BlockClear: &store.BlockClear{Kind: store.ClearTaskLands, Ref: "g1/a"}}})
	if err != nil {
		t.Fatal(err)
	}
	f.Script(FakeResult{Stdout: string(show)}, "task", "show", "g1/m", "--json")
	f.Script(FakeResult{Stdout: reviewShowJSON(t, "g1/m")}, "review", "show", "g1/m", "--json")
	f.Script(FakeResult{Stdout: diffText()}, "review", "show", "g1/m", "--diff")
	toReview(m)
	press(m, "down")
	drain(m, press(m, "enter"))
	if !strings.Contains(screen(m), "blocked: clears when g1/a lands") {
		t.Errorf("the detail does not say what clears the block:\n%s", screen(m))
	}
}
