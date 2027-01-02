//go:build e2e

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// prcE2ENow is the clock every mill command of these tests runs on.
var prcE2ENow = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)

// prcE2EUnsupportedLine is what a keep pass prints when the status hook does not answer
// pr-comments.
const prcE2EUnsupportedLine = "does not answer pr-comments; mill does not poll PR comments until the status command changes"

// prcE2EHook is the fake status hook: it answers status with success and pr-comments with the
// fixture file, appending one line to calls per pr-comments query.
type prcE2EHook struct {
	fixture string
	calls   string
}

// prcE2EConfigure writes the fake status hook into root's config with a status_interval of
// one millisecond, so every keep pass queries the PR comments again. Without prComments the
// hook exits 64 on pr-comments, as a hook that does not answer them does.
func prcE2EConfigure(t *testing.T, root string, prComments bool) *prcE2EHook {
	t.Helper()
	dir := t.TempDir()
	h := &prcE2EHook{fixture: filepath.Join(dir, "comments.json"), calls: filepath.Join(dir, "calls")}
	status, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "success", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	answer := `cat '` + h.fixture + `' || { echo "no fixture" >&2; exit 4; }`
	if !prComments {
		answer = `echo "pr-comments is not supported" >&2; exit 64`
	}
	script := `in=$(cat)
if [ "$MILL_HOOK_EVENT" = pr-comments ]; then
  echo "$in" >> '` + h.calls + `'
  ` + answer + `
else
  printf '%s\n' '` + string(status) + `'
fi
`
	sh := filepath.Join(dir, "status.sh")
	testenv.WriteExecutable(t, sh, []byte(script))
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	top := "status = \"sh " + sh + "\"\nstatus_interval = \"1ms\"\nhook_timeout = \"" + runwHookTimeout + "\"\n"
	if err := os.WriteFile(cfgPath, append([]byte(top), raw...), 0o644); err != nil {
		t.Fatal(err)
	}
	h.prcE2EComments(t)
	return h
}

// prcE2EComments sets the comments the forge reports for the published task.
func (h *prcE2EHook) prcE2EComments(t *testing.T, comments ...hook.PRComment) {
	t.Helper()
	if comments == nil {
		comments = []hook.PRComment{}
	}
	b, err := json.Marshal(hook.PRCommentsDocument{Schema: hook.PRCommentsSchema, Comments: comments})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.fixture, append(b, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
}

// prcE2ECalls returns how many pr-comments queries the hook answered since the last call.
func (h *prcE2EHook) prcE2ECalls(t *testing.T) int {
	t.Helper()
	b, err := os.ReadFile(h.calls)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err := os.Remove(h.calls); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return len(strings.Fields(string(b)))
}

// prcE2EEnv is the environment of every command: the fixed clock and no MILL_ORIGIN, so the
// operator actions are recorded with origin cli whatever the test process inherits.
func prcE2EEnv() Env {
	return Env{Getenv: fakeGetenv(nil), Now: func() time.Time { return prcE2ENow },
		SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}
}

// prcE2ERun runs mill in root with prcE2EEnv.
func prcE2ERun(t *testing.T, root string, args ...string) result {
	t.Helper()
	return runEnv(t, root, prcE2EEnv(), args...)
}

// prcE2EKeep runs one keep pass of goal g1 and fails the test when it fails.
func prcE2EKeep(t *testing.T, root string) result {
	t.Helper()
	r := prcE2ERun(t, root, "keep", "g1")
	if r.code != ExitOK {
		t.Fatalf("keep: %+v", r)
	}
	return r
}

// prcE2ESetup publishes g1/a to a bare remote and configures the fake status hook.
func prcE2ESetup(t *testing.T, prComments bool) (string, *prcE2EHook) {
	t.Helper()
	root, _ := publishedGoal(t)
	if r := prcE2ERun(t, root, "review", "approve", "g1/a"); r.code != ExitOK {
		t.Fatalf("approve: %+v", r)
	}
	return root, prcE2EConfigure(t, root, prComments)
}

// prcE2EStatus is the status of task.
func prcE2EStatus(t *testing.T, root, task string) string {
	t.Helper()
	tk, err := openTestStore(t, root).GetTask(context.Background(), task)
	if err != nil {
		t.Fatal(err)
	}
	return tk.Status
}

// prcE2ESendBacks returns the send_back interventions mill stats ops lists for goal.
func prcE2ESendBacks(t *testing.T, root, goal string) []statsOpsEntry {
	t.Helper()
	r := prcE2ERun(t, root, "stats", "ops", "--goal", goal, "--json")
	var doc statsOpsGoalDoc
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil || r.code != ExitOK {
		t.Fatalf("stats ops: %v %+v", err, r)
	}
	var out []statsOpsEntry
	for _, e := range doc.Interventions {
		if e.Action == store.OpSendBack {
			out = append(out, e)
		}
	}
	return out
}

// prcE2EOneSendBack asserts mill stats ops counts exactly one send-back of task by origin.
func prcE2EOneSendBack(t *testing.T, root, goal, task, origin string) {
	t.Helper()
	got := prcE2ESendBacks(t, root, goal)
	if len(got) != 1 || got[0].Origin != origin || got[0].Task != task {
		t.Fatalf("send_back interventions = %+v, want one of %s by %s", got, task, origin)
	}
}

// prcE2EHasPRCommentFinding asserts the latest findings of task include the PR comment body.
func prcE2EHasPRCommentFinding(t *testing.T, root, task, body string) {
	t.Helper()
	for _, f := range rvcFindings(t, root, task) {
		if f.Source == sendback.SourcePRComment && strings.Contains(f.Issue, body) {
			return
		}
	}
	t.Errorf("findings of %s = %+v, want a %s finding with %q", task, rvcFindings(t, root, task), sendback.SourcePRComment, body)
}

func TestPRCommentsUnconfirmedCreateOnlyANeedsItem(t *testing.T) {
	t.Parallel()
	root, h := prcE2ESetup(t, true)
	h.prcE2EComments(t, hook.PRComment{ID: "c1", Author: "ann", Path: "a.txt", Line: 1, Body: "rename this"})

	for pass := 1; pass <= 2; pass++ {
		r := prcE2EKeep(t, root)
		if n := h.prcE2ECalls(t); n != 1 {
			t.Errorf("pass %d: the hook answered %d pr-comments queries, want 1", pass, n)
		}
		if strings.Contains(r.stdout, "sent back") {
			t.Errorf("pass %d sent an unconfirmed comment back:\n%s", pass, r.stdout)
		}
		if got := rvcStates(t, root, "g1/a"); len(got) != 1 || got["c1"] != store.PRCommentNew {
			t.Fatalf("pass %d: comments = %v, want c1 new", pass, got)
		}
		if st := prcE2EStatus(t, root, "g1/a"); st != store.TaskMergeable {
			t.Fatalf("pass %d: g1/a = %s, want mergeable", pass, st)
		}
		if !rvcNeedsPRComments(t, root, "g1/a") {
			t.Errorf("pass %d: mill needs lists no pr-comments item for g1/a", pass)
		}
	}
	if got := prcE2ESendBacks(t, root, "g1"); len(got) != 0 {
		t.Errorf("send_back interventions = %+v, want none", got)
	}
}

func TestPRCommentsForgeConfirmedSendsBackOnNextKeepPassOnce(t *testing.T) {
	t.Parallel()
	root, h := prcE2ESetup(t, true)
	comment := hook.PRComment{ID: "c1", Author: "ann", URL: "https://forge.test/c1", Body: "handle the empty input"}
	h.prcE2EComments(t, comment)
	if r := prcE2EKeep(t, root); strings.Contains(r.stdout, "sent back") {
		t.Fatalf("an unconfirmed comment was sent back:\n%s", r.stdout)
	}

	comment.Confirmed = true
	h.prcE2EComments(t, comment)
	r := prcE2EKeep(t, root)
	if n := strings.Count(r.stdout, "g1/a: sent back with 1 confirmed PR comment(s)"); n != 1 {
		t.Fatalf("keep printed the send-back %d times, want 1:\n%s", n, r.stdout)
	}
	if st := prcE2EStatus(t, root, "g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a = %s after the send-back, want pending", st)
	}
	prcE2EHasPRCommentFinding(t, root, "g1/a", comment.Body)

	// The forge keeps reporting the comment confirmed: it is not sent again.
	r = prcE2EKeep(t, root)
	if strings.Contains(r.stdout, "sent back") {
		t.Errorf("the next pass sent g1/a back again:\n%s", r.stdout)
	}
	if got := rvcStates(t, root, "g1/a"); got["c1"] != store.PRCommentSent {
		t.Errorf("comments = %v, want c1 sent", got)
	}
	prcE2EOneSendBack(t, root, "g1", "g1/a", store.OpOriginForge)
}

func TestPRCommentsCLIConfirmedSendsBackOnce(t *testing.T) {
	t.Parallel()
	root, h := prcE2ESetup(t, true)
	comment := hook.PRComment{ID: "c1", Author: "ann", Body: "add a test for b"}
	h.prcE2EComments(t, comment, hook.PRComment{ID: "c2", Author: "bob", Body: "nit: spacing"})
	prcE2EKeep(t, root)
	if got := rvcStates(t, root, "g1/a"); got["c1"] != store.PRCommentNew || got["c2"] != store.PRCommentNew {
		t.Fatalf("comments = %v, want c1 and c2 new", got)
	}

	r := prcE2ERun(t, root, "review", "changes", "g1/a", "--comments", "c1")
	if r.code != ExitOK {
		t.Fatalf("review changes --comments: %+v", r)
	}
	if st := prcE2EStatus(t, root, "g1/a"); st != store.TaskPending {
		t.Fatalf("g1/a = %s after review changes, want pending", st)
	}
	prcE2EHasPRCommentFinding(t, root, "g1/a", comment.Body)

	// The next keep pass, with the forge reporting the same comments, sends nothing again.
	r = prcE2EKeep(t, root)
	if strings.Contains(r.stdout, "sent back") {
		t.Errorf("keep sent g1/a back after review changes did:\n%s", r.stdout)
	}
	if got := rvcStates(t, root, "g1/a"); got["c1"] != store.PRCommentSent || got["c2"] != store.PRCommentNew {
		t.Errorf("comments = %v, want c1 sent and c2 new", got)
	}
	prcE2EOneSendBack(t, root, "g1", "g1/a", store.OpOriginCLI)
}

func TestPRCommentsIgnoredNeverReturn(t *testing.T) {
	t.Parallel()
	root, h := prcE2ESetup(t, true)
	c1 := hook.PRComment{ID: "c1", Author: "ann", Body: "use tabs"}
	c2 := hook.PRComment{ID: "c2", Author: "bob", Body: "use spaces"}
	h.prcE2EComments(t, c1, c2)
	prcE2EKeep(t, root)
	if r := prcE2ERun(t, root, "review", "comments", "g1/a", "--ignore", "c1"); r.code != ExitOK {
		t.Fatalf("ignore c1: %+v", r)
	}

	// The forge reports c1 again, now even confirmed, with a new body: it stays ignored.
	c1.Confirmed, c1.Body = true, "use tabs, really"
	h.prcE2EComments(t, c1, c2)
	r := prcE2EKeep(t, root)
	if n := h.prcE2ECalls(t); n != 2 {
		t.Errorf("the hook answered %d pr-comments queries over two passes, want 2", n)
	}
	if strings.Contains(r.stdout, "sent back") {
		t.Errorf("keep sent an ignored comment back:\n%s", r.stdout)
	}
	if got := rvcStates(t, root, "g1/a"); got["c1"] != store.PRCommentIgnored || got["c2"] != store.PRCommentNew {
		t.Fatalf("comments = %v, want c1 ignored and c2 new", got)
	}
	if st := prcE2EStatus(t, root, "g1/a"); st != store.TaskMergeable {
		t.Fatalf("g1/a = %s, want mergeable", st)
	}

	if r := prcE2ERun(t, root, "review", "comments", "g1/a", "--ignore", "c2"); r.code != ExitOK {
		t.Fatalf("ignore c2: %+v", r)
	}
	c2.Confirmed = true
	h.prcE2EComments(t, c1, c2)
	prcE2EKeep(t, root)
	if got := rvcStates(t, root, "g1/a"); got["c1"] != store.PRCommentIgnored || got["c2"] != store.PRCommentIgnored {
		t.Fatalf("comments = %v, want c1 and c2 ignored", got)
	}
	if rvcNeedsPRComments(t, root, "g1/a") {
		t.Error("mill needs lists a pr-comments item for g1/a whose comments are all ignored")
	}
	list, err := openTestStore(t, root).ListPRComments(context.Background(), "g1/a")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.ID == "c1" && c.Body != "use tabs" {
			t.Errorf("the ignored c1 was updated from the forge: body %q", c.Body)
		}
	}
	if st := prcE2EStatus(t, root, "g1/a"); st != store.TaskMergeable {
		t.Errorf("g1/a = %s, want mergeable", st)
	}
	if got := prcE2ESendBacks(t, root, "g1"); len(got) != 0 {
		t.Errorf("send_back interventions = %+v, want none", got)
	}
}

// prcE2EScript is the fake runner script of rwRepo's g2/a with two attempts: the first writes
// w.txt, the second, after the send-back, fixes it. aFirst is the content the first
// implementer step writes.
func prcE2EScript(aFirst string) string {
	step := func(body string) string {
		return `{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "` + body + `\n"}}`
	}
	verdict := `{"output": {"verdict": "pass", "summary": "ok", "findings": []}}`
	return `{"tasks": {"g2/a": {"implementer": [` + step(aFirst) + `, ` + step("fixed") + `],
  "verifier": [` + verdict + `, ` + verdict + `]}}}`
}

func TestPRCommentsSendBackDuringRunWatchIsPickedUpByTheScheduler(t *testing.T) {
	t.Parallel()
	root, bare := rwRepo(t, "")
	scriptPath := filepath.Join(root, "script.json")
	if err := os.WriteFile(scriptPath, []byte(prcE2EScript("w")), 0o644); err != nil {
		t.Fatal(err)
	}
	h := prcE2EConfigure(t, root, true)
	comment := hook.PRComment{ID: "c1", Author: "ann", Body: "w.txt must say fixed", Confirmed: true}

	ctx, cancel := context.WithTimeout(context.Background(), testenv.HangLimit(t))
	defer cancel()
	var first string    // the review branch head before the send-back
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		waits++
		switch {
		case waits == 1:
			// The run published g2/a and its watch passed once: the forge confirms a comment.
			first = remoteRefs(t, bare)["refs/heads/review/g2/a"]
			if first == "" {
				t.Error("g2/a was not published before the watch waited")
				return false
			}
			// Whether the run reloads the script or not, the next implementer step fixes w.txt.
			if err := os.WriteFile(scriptPath, []byte(prcE2EScript("fixed")), 0o644); err != nil {
				t.Error(err)
				return false
			}
			h.prcE2EComments(t, comment)
			return ctx.Err() == nil
		case hung():
			t.Error("the watch never re-published the sent-back g2/a")
			return false
		}
		head := remoteRefs(t, bare)["refs/heads/review/g2/a"]
		if st := prcE2EStatus(t, root, "g2/a"); (st == store.TaskCIGreen || st == store.TaskMergeable) && head != first {
			return false // picked up, run again, re-published and passed CI: stop the watch
		}
		return ctx.Err() == nil
	}
	var out, errb bytes.Buffer
	env := prcE2EEnv()
	env.Stdout, env.Stderr, env.Dir, env.KeepWait, env.RunWatch = &out, &errb, root, wait, true
	code := Run(ctx, env, []string{"run", "g2"})
	if code != ExitOK || t.Failed() {
		t.Fatalf("run: code %d after %d waits\nstdout:\n%s\nstderr:\n%s", code, waits, out.String(), errb.String())
	}
	stdout := out.String()
	for _, want := range []string{"g2/a: sent back with 1 confirmed PR comment(s)", "Goal g2 has new tasks; running them."} {
		if n := strings.Count(stdout, want); n != 1 {
			t.Errorf("output has %q %d times, want 1:\n%s", want, n, stdout)
		}
	}
	if got := rvcStates(t, root, "g2/a"); got["c1"] != store.PRCommentSent {
		t.Errorf("comments = %v, want c1 sent", got)
	}
	head := remoteRefs(t, bare)["refs/heads/review/g2/a"]
	if got := gitC(t, bare, "show", head+":w.txt"); strings.TrimSpace(got) != "fixed" {
		t.Errorf("w.txt on the re-published review branch = %q, want fixed", got)
	}
	prcE2EHasPRCommentFinding(t, root, "g2/a", comment.Body)
	prcE2EOneSendBack(t, root, "g2", "g2/a", store.OpOriginForge)
}

func TestPRCommentsHookWithoutPRCommentsIsReportedOnce(t *testing.T) {
	t.Parallel()
	root, h := prcE2ESetup(t, false)

	r := prcE2EKeep(t, root)
	if n := strings.Count(r.stdout, prcE2EUnsupportedLine); n != 1 {
		t.Fatalf("first pass reported the unsupported hook %d times, want 1:\n%s", n, r.stdout)
	}
	if n := h.prcE2ECalls(t); n != 1 {
		t.Errorf("first pass asked the hook %d times, want 1", n)
	}
	for pass := 2; pass <= 3; pass++ {
		r := prcE2EKeep(t, root)
		if strings.Contains(r.stdout, prcE2EUnsupportedLine) || strings.Contains(r.stderr, prcE2EUnsupportedLine) {
			t.Errorf("pass %d reported the unsupported hook again:\n%s\n%s", pass, r.stdout, r.stderr)
		}
		if n := h.prcE2ECalls(t); n != 0 {
			t.Errorf("pass %d asked the hook %d times for pr-comments, want 0", pass, n)
		}
	}

	evs, err := openTestStore(t, root).Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range evs {
		if e.Kind == "pr-comments-unsupported" {
			n++
		}
	}
	if n != 1 {
		t.Errorf("%d pr-comments-unsupported events, want 1", n)
	}
	if st := prcE2EStatus(t, root, "g1/a"); st != store.TaskMergeable {
		t.Errorf("g1/a = %s, want mergeable", st)
	}
}
