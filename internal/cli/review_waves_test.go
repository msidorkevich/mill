package cli

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// wavesTPlan is goal g2: a chain a <- b <- c, an independent d on a landed x, and a fan-in e
// on a and d.
const wavesTPlan = `{
  "goal": "Waves",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "a", "acceptance": ["a"], "checks": ["true"], "owns": ["a.txt"], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "b", "acceptance": ["b"], "checks": ["true"], "owns": ["b.txt"], "depends_on": ["a"], "size": "S"},
    {"id": "c", "title": "C", "kind": "implement", "spec": "c", "acceptance": ["c"], "checks": ["true"], "owns": ["c.txt"], "depends_on": ["b"], "size": "S"},
    {"id": "x", "title": "X", "kind": "implement", "spec": "x", "acceptance": ["x"], "checks": ["true"], "owns": ["x.txt"], "depends_on": [], "size": "S"},
    {"id": "d", "title": "D", "kind": "implement", "spec": "d", "acceptance": ["d"], "checks": ["true"], "owns": ["d.txt"], "depends_on": ["x"], "size": "S"},
    {"id": "e", "title": "E", "kind": "implement", "spec": "e", "acceptance": ["e"], "checks": ["true"], "owns": ["e.txt"], "depends_on": ["a", "d"], "size": "S"}
  ]
}`

// wavesTPublish marks task id published on review/<id> targeting onto, with a publish hook
// run that reported prURL ("" for a hook that printed none).
func wavesTPublish(t *testing.T, root, id, onto, prURL string) {
	t.Helper()
	setStatus(t, root, id, store.TaskPublished)
	s := openTestStore(t, root)
	ctx := context.Background()
	if err := s.SaveBranch(ctx, store.Branch{TaskID: id, Name: "mill/" + id, Base: "main", PublishedRef: "review/" + id, PublishedSHA: "abc"}); err != nil {
		t.Fatal(err)
	}
	g, _ := store.SplitTaskID(id)
	if _, err := s.AppendEvent(ctx, "task-published", g, id, map[string]string{"ref": "review/" + id, "onto": onto}); err != nil {
		t.Fatal(err)
	}
	tail := "pushed\n"
	if prURL != "" {
		tail = "opened pull request " + prURL + "\n"
	}
	if _, err := s.AppendEvent(ctx, "hook-run", g, id, map[string]any{"event": "publish", "exit_code": 0, "output_tail": tail}); err != nil {
		t.Fatal(err)
	}
}

// wavesTRepo builds goal g2 of wavesTPlan with x landed, a, b, c and d published (b on a, c
// on b, a and d on main) and e approved but queued behind a and d.
func wavesTRepo(t *testing.T) string {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, wavesTPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	setStatus(t, root, "g2/x", store.TaskLanded)
	wavesTPublish(t, root, "g2/a", "main", "https://example.test/pr/1")
	wavesTPublish(t, root, "g2/b", "review/g2/a", "https://example.test/pr/2")
	wavesTPublish(t, root, "g2/c", "review/g2/b", "")
	wavesTPublish(t, root, "g2/d", "main", "https://example.test/pr/4")
	setStatus(t, root, "g2/e", store.TaskVerified)
	if err := openTestStore(t, root).ApproveTask(context.Background(), "g2/e", 1); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestReviewWavesGroupsStackedPRsIntoRounds(t *testing.T) {
	t.Parallel()
	root := wavesTRepo(t)
	r := run(t, root, nil, "review", "waves")
	if r.code != ExitOK {
		t.Fatalf("waves: %+v", r)
	}
	want := `Round 1 (merge now, any order):
  g2/a  https://example.test/pr/1  into main
  g2/d  https://example.test/pr/4  into main

Round 2 (after round 1; GitHub retargets to main):
  g2/b  https://example.test/pr/2  into review/g2/a  waits for #1 (g2/a)

Round 3 (after round 2; GitHub retargets to main):
  g2/c  review/g2/c  into review/g2/b  waits for #2 (g2/b)
`
	if !strings.HasPrefix(r.stdout, want) {
		t.Fatalf("waves stdout:\n%s\nwant prefix:\n%s", r.stdout, want)
	}
}

func TestReviewWavesListsQueuedFanInAfterRounds(t *testing.T) {
	t.Parallel()
	root := wavesTRepo(t)
	r := run(t, root, nil, "review", "waves")
	if r.code != ExitOK {
		t.Fatalf("waves: %+v", r)
	}
	line := "g2/e: publishes after g2/a, g2/d land"
	i, j := strings.Index(r.stdout, line), strings.Index(r.stdout, "Round 3")
	if i < 0 || j < 0 || i < j {
		t.Fatalf("queued fan-in not listed after the rounds:\n%s", r.stdout)
	}
	if !strings.HasSuffix(r.stdout, line+"\n") {
		t.Fatalf("waves does not end with the queued line:\n%s", r.stdout)
	}
}

func TestReviewWavesQueuedLineSaysLandsForOneTask(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, wavesTPlan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	setStatus(t, root, "g2/x", store.TaskLanded)
	setStatus(t, root, "g2/d", store.TaskLanded)
	wavesTPublish(t, root, "g2/a", "main", "https://example.test/pr/1")
	setStatus(t, root, "g2/e", store.TaskVerified)
	if err := openTestStore(t, root).ApproveTask(context.Background(), "g2/e", 1); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "review", "waves")
	if r.code != ExitOK {
		t.Fatalf("waves: %+v", r)
	}
	if !strings.HasSuffix(r.stdout, "g2/e: publishes after g2/a lands\n") {
		t.Fatalf("waves line for one task:\n%s", r.stdout)
	}
}

func TestReviewWavesJSONDocument(t *testing.T) {
	t.Parallel()
	root := wavesTRepo(t)
	r := run(t, root, nil, "review", "waves", "--json")
	if r.code != ExitOK {
		t.Fatalf("waves --json: %+v", r)
	}
	var doc reviewWavesDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("not one JSON document: %v\n%s", err, r.stdout)
	}
	want := reviewWavesDoc{
		Schema: "mill/review-waves@1",
		Rounds: []waveRound{
			{Round: 1, Tasks: []waveTask{
				{TaskID: "g2/a", GoalID: "g2", PRURL: "https://example.test/pr/1", ReviewBranch: "review/g2/a", TargetBranch: "main", WaitFor: []string{}, Mergeable: true},
				{TaskID: "g2/d", GoalID: "g2", PRURL: "https://example.test/pr/4", ReviewBranch: "review/g2/d", TargetBranch: "main", WaitFor: []string{}, Mergeable: true},
			}},
			{Round: 2, Tasks: []waveTask{
				{TaskID: "g2/b", GoalID: "g2", PRURL: "https://example.test/pr/2", ReviewBranch: "review/g2/b", TargetBranch: "review/g2/a", WaitFor: []string{"g2/a"}},
			}},
			{Round: 3, Tasks: []waveTask{
				{TaskID: "g2/c", GoalID: "g2", ReviewBranch: "review/g2/c", TargetBranch: "review/g2/b", WaitFor: []string{"g2/b"}},
			}},
		},
		Queued: []waveQueued{{TaskID: "g2/e", GoalID: "g2", After: []string{"g2/a", "g2/d"}}},
	}
	if !reflect.DeepEqual(doc, want) {
		t.Fatalf("doc = %+v\nwant %+v", doc, want)
	}
	if !strings.Contains(r.stdout, `"mergeable": false`) || !strings.Contains(r.stdout, `"mergeable": true`) {
		t.Fatalf("waves --json lacks the mergeable field:\n%s", r.stdout)
	}
}

func TestReviewWavesFiltersByGoal(t *testing.T) {
	t.Parallel()
	root := wavesTRepo(t)
	wavesTPublish(t, root, "g1/a", "main", "https://example.test/pr/9")

	all := run(t, root, nil, "review", "waves")
	if all.code != ExitOK || !strings.Contains(all.stdout, "g1/a") || !strings.Contains(all.stdout, "g2/a") {
		t.Fatalf("waves without --goal: %+v", all)
	}
	g1 := run(t, root, nil, "review", "waves", "--goal", "g1")
	want := "Round 1 (merge now, any order):\n  g1/a  https://example.test/pr/9  into main\n"
	if g1.code != ExitOK || g1.stdout != want {
		t.Fatalf("waves --goal g1: %+v\nwant:\n%s", g1, want)
	}
	g2 := run(t, root, nil, "review", "waves", "--goal", "g2", "--json")
	var doc reviewWavesDoc
	if err := json.Unmarshal([]byte(g2.stdout), &doc); err != nil || g2.code != ExitOK {
		t.Fatalf("waves --goal g2 --json: %v %+v", err, g2)
	}
	if doc.Goal != "g2" || strings.Contains(g2.stdout, "g1/") || len(doc.Rounds) != 3 {
		t.Fatalf("waves --goal g2 --json:\n%s", g2.stdout)
	}
	if r := run(t, root, nil, "review", "waves", "--goal", "nope"); r.code != ExitError {
		t.Fatalf("unknown goal: %+v", r)
	}
}

func TestReviewWavesWithNothingOpen(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	r := run(t, root, nil, "review", "waves")
	if r.code != ExitOK || r.stdout != "No open review branches.\n" {
		t.Fatalf("waves: %+v", r)
	}
}

const wavesTHint = "Stacked PRs published: see `mill review waves --goal g2` for the merge order.\n"

func TestReviewApproveOmitsWavesHintWithoutStackedPR(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	r := run(t, root, nil, "review", "approve", "g2/a")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Published g2/a") || strings.Contains(r.stdout, "Stacked PRs") {
		t.Fatalf("approve base PR: %+v", r)
	}
}

func TestReviewApprovePointsAtWavesAfterStackedPublish(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	if r := run(t, root, nil, "review", "approve", "g2/a"); r.code != ExitOK {
		t.Fatalf("approve a: %+v", r)
	}
	r := run(t, root, nil, "review", "approve", "g2/b")
	if r.code != ExitOK || !strings.HasSuffix(r.stdout, "into review/g2/a.\n"+wavesTHint) || strings.Count(r.stdout, "Stacked PRs") != 1 {
		t.Fatalf("approve stacked PR: %+v", r)
	}
}

func TestKeepPointsAtWavesAfterPublishingStackedPRFromQueue(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	if r := run(t, root, nil, "review", "approve", "g2/b"); r.code != ExitOK || strings.Contains(r.stdout, "Stacked PRs") {
		t.Fatalf("queue b: %+v", r)
	}
	if r := run(t, root, nil, "review", "approve", "g2/a"); r.code != ExitOK || strings.Contains(r.stdout, "Stacked PRs") {
		t.Fatalf("approve a: %+v", r)
	}
	r := run(t, root, nil, "keep", "g2")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Published from queue") || !strings.HasSuffix(r.stdout, wavesTHint) || strings.Count(r.stdout, "Stacked PRs") != 1 {
		t.Fatalf("keep: %+v", r)
	}
}

func TestKeepJSONOmitsWavesHint(t *testing.T) {
	t.Parallel()
	root, _ := chainPublished(t, false)
	for _, id := range []string{"g2/b", "g2/a"} {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
	}
	r := run(t, root, nil, "keep", "g2", "--json")
	if r.code != ExitOK || strings.Contains(r.stdout+r.stderr, "Stacked PRs") || !strings.Contains(r.stdout, `"g2/b"`) {
		t.Fatalf("keep --json: %+v", r)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("keep --json is not one document: %v\n%s", err, r.stdout)
	}
}
