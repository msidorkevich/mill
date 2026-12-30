//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// These tests drive a whole mill process with the fake runner and a fake forge (a bare remote
// and hook scripts that record their documents): merges land, queued work starts and children
// move onto the base and are marked ready while other work is held, without an operator.

// mkmFixerRepo is kwrRepo with a third task d that depends on m: d is approved before m is
// published, so it waits in the approval queue for m to land. p's restack is blocked and its
// gate is red until its fixer, held on barrier "fix", writes the fix.
func mkmFixerRepo(t *testing.T, g *gates) (root, bare, log string) {
	t.Helper()
	log = filepath.Join(t.TempDir(), "agents")
	var held string
	if err := json.Unmarshal([]byte(rmrShell(t, log, g.dir, "fix")), &held); err != nil {
		t.Fatal(err)
	}
	pShell, err := json.Marshal("if [ -f p.txt ]; then " + held + "; echo fixed > p.txt; else echo x > p.txt; fi")
	if err != nil {
		t.Fatal(err)
	}
	done := `"output": {"summary": "s", "files_changed": [], "notes": ""}`
	verdict := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	script := `{"tasks": {
  "g1/p": {"implementer": [{"shell": ` + string(pShell) + `, ` + done + `}], "verifier": [` + verdict + `]},
  "g1/m": ` + taskSteps(`{"m.txt": "x\n"}`) + `,
  "g1/d": ` + taskSteps(`{"d.txt": "x\n"}`) + `
}}`
	root = schedRepoCfg(t, script, loopE2EParallel)
	approvePlan(t, root, "g1", schedPlan(t, g, "Fixer, merge and dependent",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "m", file: "m.txt"},
		schedTask{id: "d", file: "d.txt", deps: []string{"m"}}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	bare = addRemote(t, root)
	if r := run(t, root, nil, "review", "approve", "g1/d"); r.code != ExitOK || !strings.Contains(r.stdout, "approved g1/d: queued") {
		t.Fatalf("approve g1/d: %+v", r)
	}
	for _, id := range []string{"g1/p", "g1/m"} {
		if r := run(t, root, nil, "review", "approve", id); r.code != ExitOK {
			t.Fatalf("approve %s: %+v", id, r)
		}
	}
	s := openTestStore(t, root)
	for _, id := range []string{"g1/p", "g1/m"} {
		if st, _ := statusOf(t, s, id); st != store.TaskPublished {
			t.Fatalf("%s = %s, want published", id, st)
		}
	}
	if d, err := s.GetTask(context.Background(), "g1/d"); err != nil || d.Status != store.TaskVerified || !d.Approved {
		t.Fatalf("g1/d = %+v (%v), want verified and approved (queued)", d, err)
	}
	if err := s.BlockRestack(context.Background(), "g1/p", store.TaskPublished, "sync: restacking onto main failed"); err != nil {
		t.Fatal(err)
	}
	path := project.PathsAt(root).Config
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), `check_cmd = "true"`, `check_cmd = "! test -f p.txt || grep -q fixed p.txt"`, 1)
	if err := os.WriteFile(path, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	f := forge(t, bare)
	forgeCommit(t, f, "base.txt", "moved\n", "move main")
	gitC(t, f, "push", "-q", "origin", "main")
	return root, bare, log
}

func TestMergeLandsAndTaskStartsWhileCIFixerQueued(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, log := mkmFixerRepo(t, g)
	s := openTestStore(t, root)
	f := forge(t, bare)
	r := loopE2EStart(t, root, g, &loopE2EWaits{}, "run")

	// The run's keeper pass queues p's fixer, which is held on its barrier.
	waitSched(t, r, "p's queued fixer to start", func() bool { return kwrFixerHeld(t, log) })
	if got := kwrRunning(t, s); len(got) != 1 || !strings.HasSuffix(got[0], " g1/p") {
		t.Fatalf("running keeper work = %v, want the queued gate or CI fixer of g1/p", got)
	}
	// m's PR merges meanwhile: m lands and d, its dependent, starts its review on main.
	mergeReview(t, f, "g1/m")
	waitStatus(t, s, r, "g1/m", store.TaskLanded)
	waitSched(t, r, "g1/d to be restacked onto main", func() bool {
		b, err := s.GetBranch(context.Background(), "g1/d")
		return err == nil && b.Base == "main"
	})
	if !kwrFixerHeld(t, log) {
		t.Fatalf("p's fixer is no longer held after m landed and d started on main:\n%s", r.stdout)
	}
	g.release(t, "fix")
	kwrFixed(t, s, r, bare)
	waitSched(t, r, "g1/d to be published onto main", func() bool {
		st, _ := statusOf(t, s, "g1/d")
		b, err := s.GetBranch(context.Background(), "g1/d")
		return err == nil && st == store.TaskPublished && b.PublishedOnto == "main" &&
			remoteRefs(t, bare)["refs/heads/review/g1/d"] == b.PublishedSHA
	})
}

// mkmDoc is the part of a hook document the tests read.
type mkmDoc struct {
	Event        string `json:"event"`
	TaskID       string `json:"task_id"`
	BaseBranch   string `json:"base_branch"`
	PreviousBase string `json:"previous_base"`
	HeadSHA      string `json:"head_sha"`
}

// mkmForge is the fake forge's hooks: on_publish, on_update and the status hook each append
// the document they get, on one line, to log. The status hook answers a status query with the
// state in <dir>/<goal>_<task>.state (pending when there is none) and every other event with
// success.
type mkmForge struct{ dir, log string }

func (fg *mkmForge) docs(t *testing.T) []mkmDoc {
	t.Helper()
	raw, err := os.ReadFile(fg.log)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	var out []mkmDoc
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var d mkmDoc
		if err := json.Unmarshal([]byte(line), &d); err != nil {
			t.Fatalf("hook document %q: %v", line, err)
		}
		out = append(out, d)
	}
	return out
}

func (fg *mkmForge) count(t *testing.T, event, id string) int {
	t.Helper()
	n := 0
	for _, d := range fg.docs(t) {
		if d.Event == event && d.TaskID == id {
			n++
		}
	}
	return n
}

func (fg *mkmForge) setState(t *testing.T, id, state string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(fg.dir, strings.ReplaceAll(id, "/", "_")+".state"), []byte(state+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
}

// mkmStackRepo makes a repo cloned from a bare remote with the fake forge and restack_gate =
// "ci", whose goal g1 stacks c on p and gc on c, run to verified and published as a stack.
func mkmStackRepo(t *testing.T, g *gates) (root, bare string, fg *mkmForge) {
	t.Helper()
	fg = &mkmForge{dir: t.TempDir()}
	fg.log = filepath.Join(fg.dir, "docs.log")
	logDoc := `in=$(cat); doc=$(printf '%s' "$in" | tr -d '\n'); printf '%s\n' "$doc" >> '` + fg.log + `'; `
	pub := logDoc + `exit 0`
	// A pr-state query is answered from the bare remote: merged once the branch is on main.
	bare = filepath.Join(t.TempDir(), "remote.git")
	status := logDoc + `case "$MILL_HOOK_EVENT" in
pr-state) br=$(printf '%s' "$doc" | sed -n 's/.*"branch":"\([^"]*\)".*/\1/p'); st=open
  git -C '` + bare + `' merge-base --is-ancestor "refs/heads/$br" refs/heads/main 2>/dev/null && st=merged
  printf '{"schema":"mill/pr-state@1","number":1,"state":"%s","target":"main","url":""}\n' "$st"; exit 0;;
pr-list) echo '{"schema":"mill/pr-list@1","prs":[]}'; exit 0;;
status) ;;
*) exit 0;;
esac
id=$(printf '%s' "$doc" | sed -n 's/.*"task_id":"\([^"]*\)".*/\1/p')
f='` + fg.dir + `'/$(echo "$id" | tr / _).state
st=pending; [ -f "$f" ] && st=$(cat "$f")
printf '{"schema":"mill/status@1","state":"%s","url":"","checks":[]}\n' "$st"
`
	pubSh := filepath.Join(fg.dir, "publish.sh")
	statusSh := filepath.Join(fg.dir, "status.sh")
	for p, body := range map[string]string{pubSh: pub, statusSh: status} {
		testenv.WriteExecutable(t, p, []byte(body))
	}

	gitC(t, t.TempDir(), "init", "-q", "--bare", "--initial-branch=main", bare)
	seed := gitRepo(t)
	gitC(t, seed, "checkout", "-q", "-b", "main")
	gitC(t, seed, "commit", "-q", "--allow-empty", "-m", "initial")
	gitC(t, seed, "remote", "add", "origin", bare)
	gitC(t, seed, "push", "-q", "origin", "main")

	root = filepath.Join(t.TempDir(), "work")
	gitC(t, t.TempDir(), "clone", "-q", bare, root)
	if resolved, err := filepath.EvalSymlinks(root); err == nil {
		root = resolved
	}
	if r := run(t, root, nil, "init"); r.code != ExitOK {
		t.Fatalf("init: %+v", r)
	}
	cfg := `check_cmd = "true"
max_attempts = 1
` + loopE2EParallel + `worktree_root = "` + t.TempDir() + `"
on_publish = "sh ` + pubSh + `"
on_update = "sh ` + pubSh + `"
status = "sh ` + statusSh + `"
status_interval = "1ms"
restack_gate = "ci"
publish_stacked = true
hook_timeout = "` + runwHookTimeout + `"

[runner]
kind = "fake"
fake_script = "script.json"
[budget.task]
usd = 0.0
`
	script := schedScript(map[string]string{"g1/p": "p.txt", "g1/c": "c.txt", "g1/gc": "gc.txt"})
	if err := os.WriteFile(project.PathsAt(root).Config, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := gitx.CommitAll(context.Background(), root, "setup"); err != nil {
		t.Fatal(err)
	}
	gitC(t, root, "push", "-q", "origin", "main")
	approvePlan(t, root, "g1", schedPlan(t, g, "Stack",
		schedTask{id: "p", file: "p.txt"},
		schedTask{id: "c", file: "c.txt", deps: []string{"p"}},
		schedTask{id: "gc", file: "gc.txt", deps: []string{"c"}}))
	if r := groupBRun(t, root, "run", "g1"); r.code != ExitOK {
		t.Fatalf("run g1: %+v", r)
	}
	if r := groupBRun(t, root, "review", "approve", "--goal", "g1"); r.code != ExitOK {
		t.Fatalf("approve --goal g1: %+v", r)
	}
	s := openTestStore(t, root)
	for _, id := range []string{"g1/p", "g1/c", "g1/gc"} {
		if st, _ := statusOf(t, s, id); st != store.TaskPublished {
			t.Fatalf("%s = %s, want published", id, st)
		}
	}
	return root, bare, fg
}

func TestLandedParentChildIsRepublishedAndMarkedReady(t *testing.T) {
	t.Parallel()
	g := newGates(t)
	root, bare, fg := mkmStackRepo(t, g)
	s := openTestStore(t, root)
	// The grandchild's CI is green from the start: only its unlanded parent keeps it a draft.
	fg.setState(t, "g1/gc", "success")
	forgeMerge(t, bare, func(f string) {
		gitC(t, f, "merge", "-q", "--no-ff", "-m", "Merge review/g1/p", "origin/review/g1/p")
	})
	// One-shot keeper passes: a pass of `mill keep` re-publishes what it restacks itself, where
	// the passes of `mill run` queue that as keeper work.
	pass := func(what string) {
		t.Helper()
		if r := run(t, root, nil, "keep"); r.code != ExitOK {
			t.Fatalf("keep (%s): %+v", what, r)
		}
	}

	pass("lands g1/p")
	if st, _ := statusOf(t, s, "g1/p"); st != store.TaskLanded {
		t.Fatalf("g1/p = %s after the pass, want landed", st)
	}
	var head string
	for _, d := range fg.docs(t) {
		if d.Event == "update" && d.TaskID == "g1/c" && d.BaseBranch == "main" {
			head = d.HeadSHA
		}
	}
	if head == "" {
		t.Fatalf("g1/c was not re-published onto main in the pass that landed g1/p: %+v", fg.docs(t))
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g1/c"]; got != head {
		t.Fatalf("remote review/g1/c = %q, want the updated head %q", got, head)
	}
	// c moved in the pass that landed p: it was never left on p's landed branch.
	if n := fg.count(t, "stale", "g1/c"); n != 0 {
		t.Fatalf("g1/c got %d stale events, want none: it moved in the pass that landed g1/p", n)
	}

	// CI turns green at c's new head: c is marked ready once, for that head.
	fg.setState(t, "g1/c", "success")
	pass("marks g1/c ready")
	if n := fg.count(t, "ready", "g1/c"); n == 0 {
		t.Fatalf("g1/c was not marked ready once its CI was green: %+v", fg.docs(t))
	}
	// Later passes query c again and send no second ready event.
	seen := fg.count(t, "status", "g1/c")
	pass("queries g1/c again")
	pass("queries g1/c once more")
	if n := fg.count(t, "status", "g1/c"); n < seen+2 {
		t.Fatalf("g1/c was queried %d times in two later passes, want at least 2", n-seen)
	}
	var ready []mkmDoc
	for _, d := range fg.docs(t) {
		if d.Event == "ready" {
			ready = append(ready, d)
		}
	}
	if len(ready) != 1 || ready[0].TaskID != "g1/c" || ready[0].HeadSHA != head {
		t.Fatalf("ready events = %+v, want exactly one for g1/c at %s", ready, head)
	}
	if n := fg.count(t, "stale", "g1/c"); n != 0 {
		t.Fatalf("g1/c got %d stale events, want none", n)
	}
	if st, _ := statusOf(t, s, "g1/gc"); st == store.TaskLanded {
		t.Fatalf("g1/gc landed, want it published on unlanded g1/c")
	}
}
