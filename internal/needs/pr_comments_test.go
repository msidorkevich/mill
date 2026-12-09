package needs

import (
	"encoding/json"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

const prcNeedsPR = "https://forge.example/acme/app/pull/12"

// prcNeedsSync stores one new PR comment per id on task.
func prcNeedsSync(f *fixture, task string, ids ...string) {
	f.t.Helper()
	var in []store.PRCommentInput
	for _, id := range ids {
		in = append(in, store.PRCommentInput{ID: id, Author: "ann", Path: "a.go", Line: 1, Body: "rename x"})
	}
	if _, err := f.s.SyncPRComments(f.ctx, task, in); err != nil {
		f.t.Fatal(err)
	}
}

// prcNeedsItems returns the pr-comments items of got.
func prcNeedsItems(got []Item) []Item {
	var out []Item
	for _, it := range got {
		if it.Kind == KindPRComments {
			out = append(out, it)
		}
	}
	return out
}

func TestNeedsPRCommentsTwoNewYieldOneItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prcNeedsPR)
	prcNeedsSync(f, "g1/a", "c1", "c2")
	got := prcNeedsItems(f.compute())
	if len(got) != 1 {
		t.Fatalf("pr-comments items = %+v, want one", got)
	}
	it := got[0]
	if it.What != "2 new PR comments" || it.TaskID != "g1/a" || it.GoalID != "g1" || it.Title != "Task a" || it.PRURL != prcNeedsPR {
		t.Errorf("item = %+v, want \"2 new PR comments\" for g1/a with PR %s", it, prcNeedsPR)
	}
}

func TestNeedsPRCommentsSingleNewCommentSaysSingular(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prcNeedsPR)
	prcNeedsSync(f, "g1/a", "c1")
	got := prcNeedsItems(f.compute())
	if len(got) != 1 || got[0].What != "1 new PR comment" {
		t.Errorf("pr-comments items = %+v, want one \"1 new PR comment\"", got)
	}
}

func TestNeedsPRCommentsIgnoredAndSentYieldNoItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prcNeedsPR)
	prcNeedsSync(f, "g1/a", "ign", "sent")
	if err := f.s.IgnorePRComments(f.ctx, "g1/a", []string{"ign"}); err != nil {
		t.Fatal(err)
	}
	if err := f.s.ConfirmPRComments(f.ctx, "g1/a", []string{"sent"}, store.OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.SendBackPRComments(f.ctx, "g1/a", 1, []string{"rename x"}, "changes requested", ""); err != nil {
		t.Fatal(err)
	}
	if got := prcNeedsItems(f.compute()); len(got) != 0 {
		t.Errorf("pr-comments items = %+v, want none for ignored and sent comments", got)
	}
}

func TestNeedsPRCommentsIgnoredDoNotCountTowardNew(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prcNeedsPR)
	prcNeedsSync(f, "g1/a", "ign", "new")
	if err := f.s.IgnorePRComments(f.ctx, "g1/a", []string{"ign"}); err != nil {
		t.Fatal(err)
	}
	got := prcNeedsItems(f.compute())
	if len(got) != 1 || got[0].What != "1 new PR comment" {
		t.Errorf("pr-comments items = %+v, want one \"1 new PR comment\" (the ignored comment is not counted)", got)
	}
}

func TestNeedsPRCommentsConfirmedYieldNoItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prcNeedsPR)
	prcNeedsSync(f, "g1/a", "conf")
	if err := f.s.ConfirmPRComments(f.ctx, "g1/a", []string{"conf"}, store.OpOriginCLI); err != nil {
		t.Fatal(err)
	}
	if got := prcNeedsItems(f.compute()); len(got) != 0 {
		t.Errorf("pr-comments items = %+v, want none for a confirmed comment", got)
	}
}

func TestNeedsPRCommentsUnpublishedTaskYieldsNoItem(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	prcNeedsSync(f, "g1/a", "c1")
	if got := prcNeedsItems(f.compute()); len(got) != 0 {
		t.Errorf("pr-comments items = %+v, want none for a task that is not published", got)
	}
}

func TestNeedsPRCommentsJSONKindIsPRComments(t *testing.T) {
	t.Parallel()
	f := newFixture(t)
	f.goal([]string{"a"})
	f.publish("g1/a", "main", prcNeedsPR)
	prcNeedsSync(f, "g1/a", "c1")
	got := prcNeedsItems(f.compute())
	if len(got) != 1 {
		t.Fatalf("pr-comments items = %+v, want one", got)
	}
	raw, err := json.Marshal(got[0])
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["kind"] != "pr-comments" || doc["task_id"] != "g1/a" || doc["pr_url"] != prcNeedsPR {
		t.Errorf("JSON item = %s, want kind pr-comments with task_id g1/a and pr_url %s", raw, prcNeedsPR)
	}
}
