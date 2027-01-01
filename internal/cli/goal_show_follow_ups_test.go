package cli

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

const gsfHeader = "Follow-ups (non-blocking verifier findings)\n"

// gsfRepo returns a repository whose goal g1 has the approved tasks g1/a and g1/b.
func gsfRepo(t *testing.T) (string, *store.Store) {
	t.Helper()
	root := planRepo(t)
	run(t, root, nil, "plan", "--file", writePlan(t, validPlan))
	if r := run(t, root, nil, "plan", "approve", "g1"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root, openTestStore(t, root)
}

func gsfRecord(t *testing.T, s *store.Store, task string, attempt int, findings ...prompt.Finding) {
	t.Helper()
	if err := s.RecordFollowUps(context.Background(), task, attempt, findings); err != nil {
		t.Fatal(err)
	}
}

func gsfShow(t *testing.T, root string, args ...string) string {
	t.Helper()
	r := run(t, root, nil, append([]string{"goal", "show", "g1"}, args...)...)
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	return r.stdout
}

func TestGoalShowFollowUpsListsEachOnce(t *testing.T) {
	t.Parallel()
	root, s := gsfRepo(t)
	named := prompt.Finding{File: "a.go", Line: 3, Issue: "rename x"}
	gsfRecord(t, s, "g1/a", 1, named)
	gsfRecord(t, s, "g1/a", 2, named, prompt.Finding{File: "b.go", Issue: "add a comment"})
	gsfRecord(t, s, "g1/b", 1, prompt.Finding{Issue: "first line\nsecond line"})

	out := gsfShow(t, root)
	// Nothing waits on the forge here.
	if strings.Contains(out, "Waiting on the forge") {
		t.Fatalf("unexpected forge section:\n%s", out)
	}
	want := "\n" + gsfHeader +
		"  b  first line\n    second line\n" +
		"  a  a.go:3: rename x\n" +
		"  a  b.go: add a comment\n"
	if !strings.HasSuffix(out, want) {
		t.Errorf("goal show does not end with %q:\n%s", want, out)
	}
}

func TestGoalShowFollowUpsPrecedeForgeWaits(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "status = \"true\"")
	wavesTPublish(t, root, "g1/a", "main", "https://example.test/o/r/pull/1205")
	s := openTestStore(t, root)
	gsfCI(t, s, "g1/a", "pending", false)
	gsfRecord(t, s, "g1/a", 1, prompt.Finding{Issue: "tidy up"})

	out := gsfShow(t, root)
	follow, forge := strings.Index(out, gsfHeader+"  a  tidy up\n"), strings.Index(out, "Waiting on the forge\n")
	if follow < 0 || forge < follow {
		t.Errorf("follow-ups are not listed before the forge section:\n%s", out)
	}
}

func TestGoalShowFollowUpsAbsentWithoutAny(t *testing.T) {
	t.Parallel()
	root, _ := gsfRepo(t)
	if out := gsfShow(t, root); strings.Contains(out, "Follow-ups") {
		t.Errorf("goal show prints a follow-up section without follow-ups:\n%s", out)
	}
	if out := gsfShow(t, root, "--json"); !strings.Contains(out, `"follow_ups": []`) {
		t.Errorf("goal show --json lacks an empty follow_ups:\n%s", out)
	}
}

func TestGoalShowFollowUpsInJSON(t *testing.T) {
	t.Parallel()
	root, s := gsfRepo(t)
	gsfRecord(t, s, "g1/a", 2, prompt.Finding{File: "a.go", Line: 3, Issue: "rename x"})

	var doc struct {
		FollowUps []store.FollowUp `json:"follow_ups"`
	}
	if err := json.Unmarshal([]byte(gsfShow(t, root, "--json")), &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.FollowUps) != 1 {
		t.Fatalf("follow_ups = %+v, want one", doc.FollowUps)
	}
	f := doc.FollowUps[0]
	if f.TaskID != "g1/a" || f.Attempt != 2 || f.File != "a.go" || f.Line != 3 || f.Issue != "rename x" || f.At.IsZero() {
		t.Errorf("follow_ups[0] = %+v", f)
	}
}

func TestReviewShowMarksNonBlockingFinding(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "status = \"true\"")
	wavesTPublish(t, root, "g1/a", "main", "https://example.test/o/r/pull/1205")
	s := openTestStore(t, root)
	head, err := gitx.Run(context.Background(), root, "rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	head = strings.TrimSpace(head)
	// review show diffs the branch from its start to its head commit.
	if err := s.SaveBranch(context.Background(), store.Branch{TaskID: "g1/a", Name: "mill/g1/a", Base: "main", StartSHA: head, HeadSHA: head}); err != nil {
		t.Fatal(err)
	}
	verdict := prompt.VerifierOutput{Verdict: "pass", Summary: "ok", Findings: []prompt.Finding{
		{Source: "verifier", File: "a.go", Line: 2, Issue: "rename x", NonBlocking: true},
	}}
	if _, err := s.AppendEvent(context.Background(), "task-verdict", "g1", "g1/a",
		map[string]any{"attempt": 1, "head": "abc", "verdict": verdict}); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "review", "show", "g1/a")
	if r.code != ExitOK || !strings.Contains(r.stdout, "a.go:2: rename x (non-blocking)\n") {
		t.Errorf("review show does not mark the non-blocking finding: %+v", r)
	}
}
