//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// e2eResolveIndependentPlan has two independent tasks on main writing README.md.
const e2eResolveIndependentPlan = `{
  "goal": "Resolve",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write README.md", "acceptance": ["README.md exists"],
     "checks": ["test -f README.md"], "owns": [], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write README.md", "acceptance": ["README.md exists"],
     "checks": ["test -f README.md"], "owns": [], "depends_on": [], "size": "S"}
  ]
}`

// e2eResolveChainPlan has a writing a.txt and b, stacked on a, writing README.md.
const e2eResolveChainPlan = `{
  "goal": "Resolve",
  "assumptions": [],
  "tasks": [
    {"id": "a", "title": "A", "kind": "implement", "spec": "write a.txt", "acceptance": ["a.txt exists"],
     "checks": ["test -f a.txt"], "owns": [], "depends_on": [], "size": "S"},
    {"id": "b", "title": "B", "kind": "implement", "spec": "write README.md", "acceptance": ["README.md exists"],
     "checks": ["test -f README.md"], "owns": [], "depends_on": ["a"], "size": "S"}
  ]
}`

// e2eResolveSteps is a per-task fake script: the implementer writes files, the verifier
// passes, and the resolver plays resolver (a JSON array of steps).
func e2eResolveSteps(files, resolver string) string {
	return `{"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": ` + files + `}],
             "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}],
             "resolver": ` + resolver + `}`
}

// e2eResolveFailStep is a resolver run that errors.
const e2eResolveFailStep = `[{"error": "cannot reconcile README.md"}]`

// e2eResolveStep is a resolver run that writes README.md as body.
func e2eResolveStep(body string) string {
	b, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	return `[{"output": {"summary": "kept both sides", "resolved": ["README.md"]}, "files": {"README.md": ` + string(b) + `}}]`
}

// e2eResolveRepo runs plan as goal g2 with a writing aFiles and b writing README.md "b\n",
// adds a bare remote and publishes both. The caller shortens the approval gate-slot poll
// first.
func e2eResolveRepo(t *testing.T, plan, aFiles string) (root, bare string) {
	t.Helper()
	script := `{"tasks": {
  "g2/a": ` + e2eResolveSteps(aFiles, e2eResolveFailStep) + `,
  "g2/b": ` + e2eResolveSteps(`{"README.md": "b\n"}`, e2eResolveFailStep) + `}}`
	root = goalRepo(t, script, "publish_stacked = true\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, plan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	if r := groupBRun(t, root, "run", "g2"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	bare = addRemote(t, root)
	for _, id := range []string{"g2/a", "g2/b"} {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
	}
	return root, bare
}

// e2eResolveSetResolver replaces task id's resolver steps in root's fake script. Each mill
// command starts the fake runner afresh, so the next command plays these steps.
func e2eResolveSetResolver(t *testing.T, root, id, steps string) {
	t.Helper()
	path := filepath.Join(root, "script.json")
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var script map[string]map[string]map[string]json.RawMessage
	if err := json.Unmarshal(data, &script); err != nil {
		t.Fatal(err)
	}
	script["tasks"][id]["resolver"] = json.RawMessage(steps)
	if data, err = json.Marshal(script); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		t.Fatal(err)
	}
}

// e2eResolveSyncBlocked publishes the chain g2/a -> g2/b, then the forge commits its own
// README.md to main and merges a's pull request. `mill sync` lands a and restacks b onto main,
// where b's README.md conflicts; b's resolver errors, so sync blocks b. It returns the repo,
// its bare remote and the remote main's tip.
func e2eResolveSyncBlocked(t *testing.T) (root, bare, tip string) {
	t.Helper()
	root, bare = e2eResolveRepo(t, e2eResolveChainPlan, `{"a.txt": "a\n"}`)
	f := forge(t, bare)
	forgeCommit(t, f, "README.md", "main's readme\n", "main: README.md")
	gitC(t, f, "fetch", "-q", "origin")
	gitC(t, f, "merge", "-q", "--no-ff", "-m", "Merge review/g2/a", "origin/review/g2/a")
	gitC(t, f, "push", "-q", "origin", "main")
	tip = gitC(t, f, "rev-parse", "HEAD")

	r := run(t, root, nil, "sync")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Blocked:") {
		t.Fatalf("sync: %+v", r)
	}
	tk, _ := openTestStore(t, root).GetTask(context.Background(), "g2/b")
	if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskPublished || !strings.Contains(tk.Reason, "README.md") {
		t.Fatalf("g2/b = %s from %q: %q", tk.Status, tk.RestackBlockedFrom, tk.Reason)
	}
	e2eResolveNoByHand(t, tk.Reason, r)
	return root, bare, tip
}

// e2eResolveNoByHand fails if reason or any output tells the user to do something by hand.
func e2eResolveNoByHand(t *testing.T, reason string, rs ...result) {
	t.Helper()
	if strings.Contains(reason, "by hand") {
		t.Errorf("reason says 'by hand': %q", reason)
	}
	for _, r := range rs {
		if strings.Contains(r.stdout, "by hand") || strings.Contains(r.stderr, "by hand") {
			t.Errorf("output says 'by hand': %+v", r)
		}
	}
}

// e2eResolveResolvers returns the origins of task id's resolver attempts numbered above n.
func e2eResolveResolvers(t *testing.T, s *store.Store, id string, n int) []string {
	t.Helper()
	atts, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var origins []string
	for _, a := range atts {
		if a.N > n && a.Role == "resolver" {
			origins = append(origins, a.Origin)
		}
	}
	return origins
}

// e2eResolveAssertRepublished checks task id is published again with no reason, its branch
// based and started on tip, holding body as README.md, and its review branch on the remote
// moved (from oldPub) to its new head.
func e2eResolveAssertRepublished(t *testing.T, root, bare, id, tip, oldPub, body string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	tk, _ := s.GetTask(ctx, id)
	if tk.Status != store.TaskPublished || tk.Reason != "" || tk.RestackBlockedFrom != "" {
		t.Fatalf("%s = %s %q from %q", id, tk.Status, tk.Reason, tk.RestackBlockedFrom)
	}
	if got := remoteRefs(t, bare)["refs/heads/main"]; got != tip {
		t.Fatalf("remote main at %s, want %s", got, tip)
	}
	br, _ := s.GetBranch(ctx, id)
	if br.Base != "main" || br.BaseSHA != tip || br.StartSHA != tip || br.GateSHA != br.HeadSHA {
		t.Errorf("%s branch = %+v, want based and started on the remote main tip %s", id, br, tip)
	}
	if head := gitC(t, root, "rev-parse", br.Name); head != br.HeadSHA {
		t.Errorf("%s at %s, recorded %s", br.Name, head, br.HeadSHA)
	}
	pub := remoteRefs(t, bare)["refs/heads/review/"+id]
	if pub == oldPub || pub != br.PublishedSHA {
		t.Errorf("review/%s = %s (was %s), recorded published %s", id, pub, oldPub, br.PublishedSHA)
	}
	if gitC(t, bare, "rev-parse", pub+"^{tree}") != gitC(t, root, "rev-parse", br.HeadSHA+"^{tree}") {
		t.Errorf("review/%s does not hold the new head %s", id, br.HeadSHA)
	}
	if got := gitC(t, bare, "show", pub+":README.md"); got+"\n" != body {
		t.Errorf("published README.md = %q, want %q", got, body)
	}
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestKeepResolvesSyncBlockedPublishedTask(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare, tip := e2eResolveSyncBlocked(t)
	s := openTestStore(t, root)
	oldPub := remoteRefs(t, bare)["refs/heads/review/g2/b"]
	n, _ := s.MaxAttemptN(context.Background(), "g2/b")
	e2eResolveSetResolver(t, root, "g2/b", e2eResolveStep("main's readme\nb\n"))

	r := groupBRun(t, root, "keep")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	e2eResolveAssertRepublished(t, root, bare, "g2/b", tip, oldPub, "main's readme\nb\n")
	if got := e2eResolveResolvers(t, s, "g2/b", n); len(got) != 1 || got[0] != store.OriginKeepResolve {
		t.Errorf("resolver attempts by origin = %v, want one %s", got, store.OriginKeepResolve)
	}
	e2eResolveNoByHand(t, "", r)
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestRetryBlockedResolvesSyncBlockedPublishedTask(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare, tip := e2eResolveSyncBlocked(t)
	s := openTestStore(t, root)
	oldPub := remoteRefs(t, bare)["refs/heads/review/g2/b"]
	n, _ := s.MaxAttemptN(context.Background(), "g2/b")
	e2eResolveSetResolver(t, root, "g2/b", e2eResolveStep("main's readme\nb\n"))

	r := groupBRun(t, root, "run", "g2", "--retry-blocked")
	if r.code != ExitOK {
		t.Fatalf("run --retry-blocked: %+v", r)
	}
	e2eResolveAssertRepublished(t, root, bare, "g2/b", tip, oldPub, "main's readme\nb\n")
	if got := e2eResolveResolvers(t, s, "g2/b", n); len(got) != 1 || got[0] != store.OriginResolve {
		t.Errorf("resolver attempts by origin = %v, want one %s", got, store.OriginResolve)
	}
	e2eResolveNoByHand(t, "", r)
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestKeepRestacksResolvesAndRepublishesTaskConflictingWithMergedSibling(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare := e2eResolveRepo(t, e2eResolveIndependentPlan, `{"README.md": "a\n"}`)
	s := openTestStore(t, root)
	oldPub := remoteRefs(t, bare)["refs/heads/review/g2/b"]
	n, _ := s.MaxAttemptN(context.Background(), "g2/b")
	e2eResolveSetResolver(t, root, "g2/b", e2eResolveStep("a\nb\n"))

	// The forge merges a's pull request: b's now conflicts with main in README.md.
	f := forge(t, bare)
	gitC(t, f, "fetch", "-q", "origin")
	gitC(t, f, "merge", "-q", "--no-ff", "-m", "Merge review/g2/a", "origin/review/g2/a")
	gitC(t, f, "push", "-q", "origin", "main")
	tip := gitC(t, f, "rev-parse", "HEAD")

	r := groupBRun(t, root, "keep")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	e2eResolveAssertRepublished(t, root, bare, "g2/b", tip, oldPub, "a\nb\n")
	if got := e2eResolveResolvers(t, s, "g2/b", n); len(got) != 1 || got[0] != store.OriginKeepResolve {
		t.Errorf("resolver attempts by origin = %v, want one %s", got, store.OriginKeepResolve)
	}
	if files := gitC(t, root, "diff", "--name-only", tip, "mill/g2/b"); files != "README.md" {
		t.Errorf("b's own changes = %q", files)
	}
	e2eResolveNoByHand(t, "", r)
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestKeepResolverFailureKeepsTaskBlockedWithItsSummaryAndBranchUnchanged(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, bare, _ := e2eResolveSyncBlocked(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, _ := s.GetBranch(ctx, "g2/b")
	oldPub := remoteRefs(t, bare)["refs/heads/review/g2/b"]
	// The resolver gives up: it reports why and leaves the conflict markers.
	e2eResolveSetResolver(t, root, "g2/b", `[{"output": {"summary": "the two READMEs cannot be merged", "resolved": []}, "files": {}}]`)

	r := groupBRun(t, root, "keep")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	tk, _ := s.GetTask(ctx, "g2/b")
	if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskPublished ||
		!strings.Contains(tk.Reason, "the two READMEs cannot be merged") {
		t.Errorf("g2/b = %s from %q: %q", tk.Status, tk.RestackBlockedFrom, tk.Reason)
	}
	if after, _ := s.GetBranch(ctx, "g2/b"); after.HeadSHA != before.HeadSHA || after.BaseSHA != before.BaseSHA || after.StartSHA != before.StartSHA {
		t.Errorf("branch row changed: %+v -> %+v", before, after)
	}
	if head := gitC(t, root, "rev-parse", before.Name); head != before.HeadSHA {
		t.Errorf("branch moved to %s, want %s", head, before.HeadSHA)
	}
	if dirty := gitC(t, before.Worktree, "status", "--porcelain"); dirty != "" {
		t.Errorf("worktree left dirty:\n%s", dirty)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g2/b"]; got != oldPub {
		t.Errorf("blocked task was re-published: review/g2/b %s, was %s", got, oldPub)
	}
	e2eResolveNoByHand(t, tk.Reason, r)
}

// Not parallel: it shortens approveGateSlotPoll for the package.
func TestTaskRebaseNoResolveAbortsConflictWithoutAttempt(t *testing.T) {
	shortApproveGateSlotPoll(t)
	root, _, _ := e2eResolveSyncBlocked(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, _ := s.GetBranch(ctx, "g2/b")
	n, _ := s.MaxAttemptN(ctx, "g2/b")
	e2eResolveSetResolver(t, root, "g2/b", e2eResolveStep("main's readme\nb\n"))

	r := groupBRun(t, root, "task", "rebase", "--no-resolve", "g2/b")
	if r.code == ExitOK || !strings.Contains(r.stderr, "README.md") {
		t.Fatalf("rebase --no-resolve: %+v", r)
	}
	if got, _ := s.MaxAttemptN(ctx, "g2/b"); got != n {
		t.Errorf("attempts = %d, want %d: no agent may run", got, n)
	}
	if after, _ := s.GetBranch(ctx, "g2/b"); after != before {
		t.Errorf("branch row changed: %+v -> %+v", before, after)
	}
	if head := gitC(t, root, "rev-parse", before.Name); head != before.HeadSHA {
		t.Errorf("branch moved to %s, want %s", head, before.HeadSHA)
	}
	if out := gitC(t, before.Worktree, "status", "--porcelain"); out != "" {
		t.Errorf("rebase not aborted, worktree:\n%s", out)
	}
	tk, _ := s.GetTask(ctx, "g2/b")
	if tk.Status != store.TaskBlocked {
		t.Errorf("g2/b = %s", tk.Status)
	}
	e2eResolveNoByHand(t, tk.Reason, r)
}
