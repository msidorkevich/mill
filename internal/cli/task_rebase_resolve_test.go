package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
)

// rebaseResolveSteps is a per-task fake script: the implementer writes files, the verifier
// passes twice (the run and the check of a resolution) and the resolver writes resolved.
func rebaseResolveSteps(files, resolved string) string {
	return `{"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": ` + files + `}],
             "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}},
                          {"output": {"verdict": "pass", "summary": "ok", "findings": []}}],
             "resolver": [{"output": {"summary": "kept both sides", "resolved": []}, "files": ` + resolved + `}]}`
}

// rebaseResolveRoles counts the agent attempts of task id by role.
func rebaseResolveRoles(t *testing.T, s *store.Store, id string) map[string]int {
	t.Helper()
	atts, err := s.Attempts(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	n := map[string]int{}
	for _, a := range atts {
		n[a.Role]++
	}
	return n
}

// rebaseResolveSoloRepo has a blocked standalone task "solo" that wrote clash.txt, and main
// moved with its own clash.txt. It returns the repo and main's tip.
func rebaseResolveSoloRepo(t *testing.T) (root, tip string) {
	t.Helper()
	script := `{"tasks": {"solo": ` + rebaseResolveSteps(`{"clash.txt": "task\n"}`, `{"clash.txt": "main\ntask\n"}`) + `}}`
	root = goalRepo(t, script, "")
	spec := `{"id": "solo", "title": "Solo", "kind": "implement", "spec": "write", "acceptance": ["ok"],
  "checks": ["test -f clash.txt"], "owns": [], "depends_on": [], "size": "S"}`
	if r := groupBRun(t, root, "task", "run", "--file", writeFile(t, spec)); r.code != ExitOK {
		t.Fatalf("task run: %+v", r)
	}
	setStatus(t, root, "solo", store.TaskBlocked)
	return root, commitOnMain(t, root, "clash.txt", "main\n")
}

func TestTaskRebaseResolvesConflictAndChecksResolution(t *testing.T) {
	t.Parallel()
	root, tip := rebaseResolveSoloRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, _ := s.GetBranch(ctx, "solo")

	r := run(t, root, nil, "task", "rebase", "solo")
	if r.code != ExitOK || !strings.Contains(r.stdout, "Rebased solo onto main") || !strings.Contains(r.stdout, "resolver resolved the conflicts") {
		t.Fatalf("rebase: %+v", r)
	}
	if n := rebaseResolveRoles(t, s, "solo"); n["resolver"] != 1 || n["verifier"] != 2 || n["implementer"] != 1 {
		t.Errorf("attempts by role = %v, want one resolver and one more verifier", n)
	}
	if ev := lastEvent(t, s, "solo", "task-gate"); ev == nil {
		t.Error("no gate ran on the resolution")
	}
	after, _ := s.GetBranch(ctx, "solo")
	if after.BaseSHA != tip || after.StartSHA != tip || after.HeadSHA == before.HeadSHA || after.GateSHA != after.HeadSHA {
		t.Errorf("branch = %+v, want base and start at main's tip %s", after, tip)
	}
	if head := gitC(t, root, "rev-parse", after.Name); head != after.HeadSHA {
		t.Errorf("branch at %s, recorded %s", head, after.HeadSHA)
	}
	if body := gitC(t, root, "show", after.HeadSHA+":clash.txt"); body != "main\ntask" {
		t.Errorf("clash.txt = %q", body)
	}
}

func TestTaskRebaseNoResolveConflictRunsNoAgent(t *testing.T) {
	t.Parallel()
	root, _ := rebaseResolveSoloRepo(t)
	ctx := context.Background()
	s := openTestStore(t, root)
	before, _ := s.GetBranch(ctx, "solo")
	roles := rebaseResolveRoles(t, s, "solo")

	r := run(t, root, nil, "task", "rebase", "--no-resolve", "solo")
	if r.code != ExitError || !strings.Contains(r.stderr, "Conflicting files:\n  clash.txt") ||
		!strings.Contains(r.stderr, "without --no-resolve to let the resolver try") || strings.Contains(r.stderr, "by hand") {
		t.Fatalf("rebase: %+v", r)
	}
	if n := rebaseResolveRoles(t, s, "solo"); n["resolver"] != 0 || n["verifier"] != roles["verifier"] {
		t.Errorf("attempts by role = %v, was %v", n, roles)
	}
	if after, _ := s.GetBranch(ctx, "solo"); after != before {
		t.Errorf("row changed: %+v -> %+v", before, after)
	}
	if head := gitC(t, root, "rev-parse", before.Name); head != before.HeadSHA {
		t.Errorf("branch at %s, want %s", head, before.HeadSHA)
	}
}

func TestTaskRebaseResolverFailureBlocksWithItsSummary(t *testing.T) {
	t.Parallel()
	// The resolver leaves the conflict markers.
	script := `{"tasks": {"solo": ` + strings.Replace(rebaseResolveSteps(`{"clash.txt": "task\n"}`, `{}`),
		`"kept both sides"`, `"the two clash.txt cannot be merged"`, 1) + `}}`
	root := goalRepo(t, script, "")
	spec := `{"id": "solo", "title": "Solo", "kind": "implement", "spec": "write", "acceptance": ["ok"],
  "checks": ["true"], "owns": [], "depends_on": [], "size": "S"}`
	if r := groupBRun(t, root, "task", "run", "--file", writeFile(t, spec)); r.code != ExitOK {
		t.Fatalf("task run: %+v", r)
	}
	setStatus(t, root, "solo", store.TaskFailed)
	commitOnMain(t, root, "clash.txt", "main\n")
	ctx := context.Background()
	s := openTestStore(t, root)
	before, _ := s.GetBranch(ctx, "solo")

	r := run(t, root, nil, "task", "rebase", "solo")
	if r.code != ExitError || !strings.Contains(r.stderr, "the two clash.txt cannot be merged") || strings.Contains(r.stderr, "by hand") {
		t.Fatalf("rebase: %+v", r)
	}
	tk, _ := s.GetTask(ctx, "solo")
	if tk.Status != store.TaskBlocked || !strings.Contains(tk.Reason, "the two clash.txt cannot be merged") || tk.RestackBlockedFrom != "" {
		t.Errorf("task = %s %q from %q", tk.Status, tk.Reason, tk.RestackBlockedFrom)
	}
	if after, _ := s.GetBranch(ctx, "solo"); after.HeadSHA != before.HeadSHA || gitC(t, root, "rev-parse", before.Name) != before.HeadSHA {
		t.Errorf("branch moved: %+v -> %+v", before, after)
	}
}

// rebaseResolvePublishedChain publishes the chain g2/a -> g2/b, then commits on a's branch a
// b.txt that conflicts with b's and blocks g2/b through the store as a restack conflict
// (RestackBlockedFrom = published). It returns the repo and its bare remote.
func rebaseResolvePublishedChain(t *testing.T) (root, bare string) {
	t.Helper()
	script := `{"tasks": {
  "g2/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g2/b": ` + rebaseResolveSteps(`{"b.txt": "b\n"}`, `{"b.txt": "a's b\nb\n"}`) + `}}`
	root = goalRepo(t, script, "publish_stacked = true\n")
	if r := run(t, root, nil, "plan", "--file", writePlan(t, chainPlan)); r.code != ExitOK {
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
	s := openTestStore(t, root)
	ctx := context.Background()
	commitInWorktree(t, s, "g2/a", "b.txt", "a's b\n")
	// Block g2/b as a restack conflict would, independent of how sync handles one.
	if err := s.BlockRestack(ctx, "g2/b", store.TaskPublished, "restack onto g2/a: conflicts in b.txt"); err != nil {
		t.Fatal(err)
	}
	if tk, _ := s.GetTask(ctx, "g2/b"); tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskPublished {
		t.Fatalf("g2/b = %s from %q", tk.Status, tk.RestackBlockedFrom)
	}
	// a's new head is published, so that b can be re-published on top of it.
	if r := run(t, root, nil, "review", "approve", "g2/a"); r.code != ExitOK {
		t.Fatalf("republish g2/a: %+v", r)
	}
	return root, bare
}

// rebaseResolveCheckRepublished checks g2/b is published again, on a's head, with the
// resolution pushed as its review branch and no implementer run beyond the first.
func rebaseResolveCheckRepublished(t *testing.T, root, bare, oldPub string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	tk, _ := s.GetTask(ctx, "g2/b")
	if tk.Status != store.TaskPublished || tk.RestackBlockedFrom != "" {
		t.Fatalf("g2/b = %s %q from %q", tk.Status, tk.Reason, tk.RestackBlockedFrom)
	}
	a, _ := s.GetBranch(ctx, "g2/a")
	br, _ := s.GetBranch(ctx, "g2/b")
	if br.BaseSHA != a.HeadSHA || br.StartSHA != a.HeadSHA || br.GateSHA != br.HeadSHA {
		t.Errorf("g2/b branch = %+v, a head %s", br, a.HeadSHA)
	}
	pub := remoteRefs(t, bare)["refs/heads/review/g2/b"]
	if pub == oldPub || pub != br.PublishedSHA {
		t.Errorf("review/g2/b = %s (was %s), recorded published %s", pub, oldPub, br.PublishedSHA)
	}
	if body := gitC(t, bare, "show", pub+":b.txt"); body != "a's b\nb" {
		t.Errorf("published b.txt = %q, want the resolution", body)
	}
	if n := rebaseResolveRoles(t, s, "g2/b"); n["implementer"] != 1 || n["resolver"] != 1 {
		t.Errorf("g2/b attempts by role = %v, want the first implementer run and one resolver", n)
	}
}

func TestTaskRebaseResolvesRestackBlockedPublishedTaskAndRepublishes(t *testing.T) {
	t.Parallel()
	root, bare := rebaseResolvePublishedChain(t)
	oldPub := remoteRefs(t, bare)["refs/heads/review/g2/b"]

	r := run(t, root, nil, "task", "rebase", "g2/b")
	if r.code != ExitOK || !strings.Contains(r.stdout, "g2/b is published again") {
		t.Fatalf("rebase: %+v", r)
	}
	rebaseResolveCheckRepublished(t, root, bare, oldPub)
}

func TestRetryBlockedResolvesRestackBlockedPublishedTaskWithoutImplementer(t *testing.T) {
	t.Parallel()
	root, bare := rebaseResolvePublishedChain(t)
	oldPub := remoteRefs(t, bare)["refs/heads/review/g2/b"]

	r := groupBRun(t, root, "run", "g2", "--retry-blocked")
	if r.code != ExitOK || strings.Contains(r.stdout, "g2/b: started") {
		t.Fatalf("retry run: %+v", r)
	}
	rebaseResolveCheckRepublished(t, root, bare, oldPub)
}
