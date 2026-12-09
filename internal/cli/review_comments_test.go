package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
)

// rvcSync stores the pull request comments in of task as the forge would report them.
func rvcSync(t *testing.T, root, task string, in ...store.PRCommentInput) {
	t.Helper()
	if _, err := openTestStore(t, root).SyncPRComments(context.Background(), task, in); err != nil {
		t.Fatal(err)
	}
}

// rvcStates returns the state of every stored comment of task by id.
func rvcStates(t *testing.T, root, task string) map[string]string {
	t.Helper()
	list, err := openTestStore(t, root).ListPRComments(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, c := range list {
		out[c.ID] = c.State
	}
	return out
}

// rvcNeedsPRComments reports whether mill needs lists a pr-comments item for task.
func rvcNeedsPRComments(t *testing.T, root, task string) bool {
	t.Helper()
	r := run(t, root, nil, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	var doc struct {
		Items []struct {
			Kind   string `json:"kind"`
			TaskID string `json:"task_id"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("needs --json: %v\n%s", err, r.stdout)
	}
	for _, it := range doc.Items {
		if it.Kind == "pr-comments" && it.TaskID == task {
			return true
		}
	}
	return false
}

// rvcFindings returns the findings of the latest attempt-findings event of task.
func rvcFindings(t *testing.T, root, task string) []prompt.Finding {
	t.Helper()
	evs, err := openTestStore(t, root).TaskEvents(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	var out []prompt.Finding
	for _, e := range evs {
		if e.Kind != "attempt-findings" {
			continue
		}
		var d struct {
			Findings []prompt.Finding `json:"findings"`
		}
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = d.Findings
	}
	return out
}

func TestReviewCommentsListsStatesAndJSON(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	if r := run(t, root, nil, "review", "comments", "g1/a"); r.code != ExitOK || !strings.Contains(r.stdout, "no PR comments on g1/a") {
		t.Fatalf("empty list: %+v", r)
	}
	rvcSync(t, root, "g1/a",
		store.PRCommentInput{ID: "c1", Author: "ann", URL: "https://forge/c1", Path: "a.go", Line: 3, Body: "rename x\nsecond line"},
		store.PRCommentInput{ID: "c2", Author: "bob", Body: "whole PR", Confirmed: true},
		store.PRCommentInput{ID: "c3", Author: "cid", Path: "b.go", Body: "drop it"},
	)
	if r := run(t, root, nil, "review", "comments", "g1/a", "--ignore", "c3"); r.code != ExitOK {
		t.Fatalf("ignore: %+v", r)
	}

	r := run(t, root, nil, "review", "comments", "g1/a")
	if r.code != ExitOK {
		t.Fatalf("comments: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	if len(lines) != 4 {
		t.Fatalf("want a header and 3 comments:\n%s", r.stdout)
	}
	want := [][]string{
		{"ID", "STATE", "AUTHOR", "WHERE", "COMMENT", "URL"},
		{"c1", "new", "ann", "a.go:3", "rename x", "https://forge/c1"},
		{"c2", "confirmed", "bob", "-", "whole PR", "-"},
		{"c3", "ignored", "cid", "b.go", "drop it", "-"},
	}
	for i, w := range want {
		pos := 0
		for _, f := range w {
			j := strings.Index(lines[i][pos:], f)
			if j < 0 {
				t.Fatalf("line %d lacks %q after column %d:\n%s", i, f, pos, r.stdout)
			}
			pos += j + len(f)
		}
	}
	if strings.Contains(r.stdout, "second line") {
		t.Errorf("list shows more than the first line of a body:\n%s", r.stdout)
	}

	r = run(t, root, nil, "review", "comments", "g1/a", "--json")
	var doc prCommentsListDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || r.code != ExitOK {
		t.Fatalf("--json: %v %+v", err, r)
	}
	if doc.Schema != "mill/pr-comments-list@1" || doc.Task != "g1/a" || len(doc.Comments) != 3 {
		t.Fatalf("doc = %+v", doc)
	}
	c := doc.Comments[0]
	if c.ID != "c1" || c.State != "new" || c.Path != "a.go" || c.Line != 3 || c.URL != "https://forge/c1" || c.Body != "rename x\nsecond line" {
		t.Errorf("c1 = %+v", c)
	}
	if doc.Comments[1].State != "confirmed" || doc.Comments[1].ConfirmOrigin != store.OpOriginForge || doc.Comments[2].State != "ignored" {
		t.Errorf("comments = %+v", doc.Comments)
	}

	if r := run(t, root, nil, "review", "comments", "nope/x"); r.code == ExitOK || !strings.Contains(r.stderr, "nope/x") {
		t.Errorf("unknown task: %+v", r)
	}
}

func TestReviewCommentsIgnoreClearsNeeds(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	setStatus(t, root, "g1/a", store.TaskPublished)
	rvcSync(t, root, "g1/a", store.PRCommentInput{ID: "c1", Body: "x"}, store.PRCommentInput{ID: "c2", Body: "y"})
	if !rvcNeedsPRComments(t, root, "g1/a") {
		t.Fatal("needs lists no pr-comments item for g1/a before the ignore")
	}

	r := run(t, root, nil, "review", "comments", "g1/a", "--ignore", "c1,zz")
	if r.code == ExitOK || !strings.Contains(r.stderr, "zz") || !strings.Contains(r.stderr, "unknown") {
		t.Fatalf("ignore of an unknown id: %+v", r)
	}
	if got := rvcStates(t, root, "g1/a"); got["c1"] != store.PRCommentNew {
		t.Fatalf("a refused ignore changed c1: %v", got)
	}

	if r := run(t, root, nil, "review", "comments", "g1/a", "--ignore", "c1, c2"); r.code != ExitOK {
		t.Fatalf("ignore: %+v", r)
	}
	for id, st := range rvcStates(t, root, "g1/a") {
		if st != store.PRCommentIgnored {
			t.Errorf("%s = %s, want ignored", id, st)
		}
	}
	if rvcNeedsPRComments(t, root, "g1/a") {
		t.Error("needs still lists the ignored comments")
	}
}

func TestReviewChangesCommentsSendsBackWithFindings(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	rvcSync(t, root, "g1/a",
		store.PRCommentInput{ID: "c1", URL: "https://forge/c1", Path: "a.go", Line: 3, Body: "rename x"},
		store.PRCommentInput{ID: "c2", Body: "whole PR"},
		store.PRCommentInput{ID: "c3", Body: "not this one"},
	)
	r := runEnv(t, root, opsCmdEnv(""), "review", "changes", "g1/a", "--comments", "c1,c2", "-m", "also add tests")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Recorded 3 finding(s) for g1/a") {
		t.Fatalf("review changes --comments: %+v", r)
	}
	tk, err := openTestStore(t, root).GetTask(context.Background(), "g1/a")
	if err != nil || tk.Status != store.TaskPending {
		t.Fatalf("g1/a = %s, %v; want pending", tk.Status, err)
	}
	got := rvcStates(t, root, "g1/a")
	if got["c1"] != store.PRCommentSent || got["c2"] != store.PRCommentSent || got["c3"] != store.PRCommentNew {
		t.Fatalf("states = %v; want c1, c2 sent and c3 new", got)
	}
	f := rvcFindings(t, root, "g1/a")
	want := []prompt.Finding{
		{Source: sendback.SourceOperator, Issue: "also add tests"},
		{Source: sendback.SourcePRComment, Issue: "a.go:3: rename x (https://forge/c1)"},
		{Source: sendback.SourcePRComment, Issue: "whole PR"},
	}
	if len(f) != len(want) {
		t.Fatalf("findings = %+v, want %+v", f, want)
	}
	for i := range want {
		if f[i].Source != want[i].Source || f[i].Issue != want[i].Issue {
			t.Errorf("finding %d = %+v, want %+v", i, f[i], want[i])
		}
	}

	r = run(t, root, nil, "stats", "ops", "--goal", "g1", "--json")
	var ops statsOpsGoalDoc
	if err := json.Unmarshal([]byte(r.stdout), &ops); err != nil || r.code != ExitOK {
		t.Fatalf("stats ops: %v %+v", err, r)
	}
	if len(ops.Interventions) != 1 || ops.Interventions[0].Action != store.OpSendBack || ops.Interventions[0].Origin != store.OpOriginCLI {
		t.Fatalf("interventions = %+v, want one send_back by cli", ops.Interventions)
	}
}

func TestReviewChangesCommentsRefusesUnknownAndSentIDs(t *testing.T) {
	t.Parallel()
	root := verifiedGoal(t)
	rvcSync(t, root, "g1/b", store.PRCommentInput{ID: "c1", Body: "fix it"})
	rvcSync(t, root, "g1/c", store.PRCommentInput{ID: "k1", Body: "fix it"})

	// --comments alone needs no -m.
	if r := run(t, root, nil, "review", "changes", "g1/b", "--comments", "c1"); r.code != ExitOK {
		t.Fatalf("review changes --comments: %+v", r)
	}
	r := run(t, root, nil, "review", "changes", "g1/b", "--comments", "c1")
	if r.code == ExitOK || !strings.Contains(r.stderr, "comment c1") || !strings.Contains(r.stderr, "sent") {
		t.Fatalf("resend of c1: %+v", r)
	}

	r = run(t, root, nil, "review", "changes", "g1/c", "--comments", "k1,zz")
	if r.code == ExitOK || !strings.Contains(r.stderr, "comment zz") || !strings.Contains(r.stderr, "unknown") {
		t.Fatalf("unknown id: %+v", r)
	}
	if got := rvcStates(t, root, "g1/c"); got["k1"] != store.PRCommentNew {
		t.Fatalf("a refused send-back changed k1: %v", got)
	}
	if tk, err := openTestStore(t, root).GetTask(context.Background(), "g1/c"); err != nil || tk.Status != store.TaskVerified {
		t.Fatalf("g1/c = %s, %v; want verified", tk.Status, err)
	}

	for _, args := range [][]string{
		{"review", "changes", "g1/c"},
		{"review", "changes", "g1/c", "--comments", "k1", "-m", "x", "--file", "y"},
	} {
		if r := run(t, root, nil, args...); r.code != ExitUsage || !strings.Contains(r.stderr, "--comments <id,id>") {
			t.Errorf("%v: %+v", args, r)
		}
	}
}
