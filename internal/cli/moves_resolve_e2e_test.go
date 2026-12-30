//go:build e2e

package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// emrResolved is docs/PROGRESS.md as the fake resolver leaves it.
const emrResolved = "both sides\n"

// emrAttemptRoles returns the roles of task id's attempts numbered above n.
func emrAttemptRoles(t *testing.T, s *store.Store, id string, n int) []string {
	t.Helper()
	atts, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	var roles []string
	for _, a := range atts {
		if a.N > n {
			roles = append(roles, a.Role)
		}
	}
	return roles
}

// emrCommit commits body as file in the worktree dir.
func emrCommit(t *testing.T, dir, file, body string) {
	t.Helper()
	path := filepath.Join(dir, file)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	gitC(t, dir, "add", file)
	gitC(t, dir, "commit", "-q", "-m", "change "+file)
}

// emrFanInScript runs g1/a and g1/b once, and the fan-in g1/c twice (its first run and the
// retry), with one resolver step that resolves docs/PROGRESS.md.
func emrFanInScript() string {
	step := `{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"c.txt": "c\n"}}`
	pass := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	return `{"tasks": {
  "g1/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": {"implementer": [` + step + `, ` + step + `],
           "verifier": [` + pass + `, ` + pass + `],
           "resolver": [{"output": {"summary": "kept both", "resolved": ["docs/PROGRESS.md"]}, "files": {"docs/PROGRESS.md": "` + strings.TrimSuffix(emrResolved, "\n") + `\n"}}]}
}}`
}

// Case 1: a fan-in task prepared on two dependencies is blocked; the dependencies then change
// and conflict with each other in docs/PROGRESS.md. `mill run --retry-blocked` resolves the
// conflict itself and the task goes on to verified.
func TestE2EMovesResolveRetryBlockedFanInConflictingDependencies(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, emrFanInScript(), "")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	s := openTestStore(t, root)
	setStatus(t, root, "g1/c", store.TaskBlocked)
	for _, d := range []struct{ id, body string }{{"g1/a", "from a\n"}, {"g1/b", "from b\n"}} {
		br, err := s.GetBranch(context.Background(), d.id)
		if err != nil {
			t.Fatal(err)
		}
		emrCommit(t, br.Worktree, "docs/PROGRESS.md", d.body)
	}
	n, err := s.MaxAttemptN(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}

	r := groupBRun(t, root, "run", "g1", "--retry-blocked")
	if r.code != ExitOK {
		t.Fatalf("run --retry-blocked: %+v", r)
	}
	tk, err := s.GetTask(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if tk.Status != store.TaskVerified {
		t.Errorf("g1/c = %s (%q), want verified", tk.Status, tk.Reason)
	}
	for _, out := range []string{tk.Reason, r.stdout, r.stderr} {
		if strings.Contains(out, "the move was aborted") {
			t.Errorf("the move was aborted instead of resolved: %q", out)
		}
	}
	if got := emrAttemptRoles(t, s, "g1/c", n); !strings.Contains(strings.Join(got, ","), "resolver") {
		t.Errorf("attempts of g1/c after the block = %v, want a resolver attempt", got)
	}
	br, err := s.GetBranch(context.Background(), "g1/c")
	if err != nil {
		t.Fatal(err)
	}
	if got := gitC(t, br.Worktree, "show", "HEAD:docs/PROGRESS.md"); got+"\n" != emrResolved {
		t.Errorf("docs/PROGRESS.md on g1/c = %q, want the resolution", got)
	}
}

// emrKeep runs `mill keep` in root with an injected clock and millisecond polls and waits.
func emrKeep(t *testing.T, root string) result {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wait := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	return runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		Now: func() time.Time { return now }, KeepWait: wait, MergeWait: wait}, "keep", "g1")
}

// emrPublished runs g1, whose task a writes a.txt, with publish = "auto" until it is
// published on a bare remote, with a status hook that reports pending. It returns the repo,
// the remote, the hook and the first published SHA.
func emrPublished(t *testing.T, resolver string) (root, bare string, h *ciPollHook, first string) {
	t.Helper()
	root = rarRepo(t, `{"tasks": {"g1/a": {
  "implementer": [{`+rarDone+`, "files": {"a.txt": "x\n"}}],
  "verifier": [`+rarPass+`, `+rarPass+`],
  "resolver": [`+resolver+`]}}}`, "max_parallel = 1\nmax_parallel_gates = 1\nmax_in_flight = 1\n")
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "Republish", schedTask{id: "a", file: "a.txt"}))
	bare = addRemote(t, root)
	h = ciPollConfigure(t, root, "1ms")
	h.ciPollScript(t, "g1/a", "pending", "")
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run: %+v", r)
	}
	tk := rpbTask(t, openTestStore(t, root), "g1/a")
	if tk.Status != store.TaskPublished {
		t.Fatalf("g1/a = %s (%q), want published", tk.Status, tk.Reason)
	}
	return root, bare, h, remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef("g1/a")]
}

// Case 2: a published task has a new commit on its branch that merges cleanly with the base
// the keeper's pass sees. The base moves on with a conflicting a.txt after that, while the
// pass asks the status hook (which pushes it), so the re-publish that follows is refused for
// conflicting with the base. `mill keep` hands the refusal to the resolving restack and
// re-publishes in the same pass.
func TestE2EMovesResolveKeepRepublishConflictWithBase(t *testing.T) {
	t.Parallel()
	root, bare, h, first := emrPublished(t, pceResolves)
	s := openTestStore(t, root)
	ctx := context.Background()
	br, err := s.GetBranch(ctx, "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	emrCommit(t, br.Worktree, "more.txt", "more\n")
	br.HeadSHA = gitC(t, br.Worktree, "rev-parse", "HEAD")
	if err := s.SaveBranch(ctx, br); err != nil {
		t.Fatal(err)
	}

	// The conflicting commit is ready in a clone of the forge; the hook pushes it the first
	// time it is asked for the green task, after the pass read the base.
	f := forge(t, bare)
	forgeCommit(t, f, "a.txt", "forge\n", "conflicting a.txt")
	script := `in=$(cat); case "$in" in *'"event":"ready"'*) exit 0;; esac
if [ ! -f '` + h.dir + `/pushed' ]; then git -C '` + f + `' push -q origin main && : > '` + h.dir + `/pushed' || exit 5; fi
cat '` + h.dir + `/g1_a.json'
`
	testenv.WriteExecutable(t, filepath.Join(h.dir, "status.sh"), []byte(script))
	h.ciPollScript(t, "g1/a", "success", "")

	r := emrKeep(t, root)
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	out := r.stdout + r.stderr
	if _, err := os.Stat(filepath.Join(h.dir, "pushed")); err != nil {
		t.Fatalf("the base never moved during the pass: %v\n%s", err, out)
	}
	if !strings.Contains(out, "g1/a: re-publish conflicts; rebasing onto") {
		t.Errorf("the refused re-publish was not handed to the restack:\n%s", out)
	}
	if strings.Contains(out, "re-publishing failed: refused") {
		t.Errorf("the re-publish was refused and left:\n%s", out)
	}
	pceAssertPublished(t, root, bare, "g1/a", "a.txt")
	if now := remoteRefs(t, bare)["refs/heads/"+publish.ReviewRef("g1/a")]; now == first {
		t.Errorf("review branch still at %s: the task was not re-published", first)
	}
	if got := emrAttemptRoles(t, s, "g1/a", 0); !strings.Contains(strings.Join(got, ","), "resolver") {
		t.Errorf("attempts of g1/a = %v, want a resolver attempt", got)
	}
}
