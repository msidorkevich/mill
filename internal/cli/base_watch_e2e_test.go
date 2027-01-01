//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// This test watches the CI of the base branch end to end with the fake runner, a bare remote,
// a scripted status hook (the fake forge, which answers base-status from a state file) and an
// on_event hook that appends to a file. The remote's main moves and its CI goes red at the new
// head: the keeper records one base-red event and Needs You says so once, the scheduler does
// not start a pending task that owns the failing package, and when the hook turns green the
// keeper records base-green, the item goes away and the task starts. Polls take milliseconds
// and time is injected.

const (
	bweTask   = "g1/a"
	bweRunURL = "https://example.test/actions/runs/42"
	bweCheck  = "unit"
	// bweLog is the failing log of the check: a gotestsum summary naming internal/foo TestBar.
	bweLog = "--- FAIL: TestBar (0.00s)\nFAIL\n=== FAIL: internal/foo TestBar (0.00s)\n"
)

// bweFake is the fake forge of the test: dir holds the status hook script and its state.
type bweFake struct {
	dir string
}

// bweSetup makes a repo with the goal g1 (one pending task g1/a owning internal/foo/**), a bare
// remote, the status hook, ci_reach_cmd and the recording on_event hook. It returns the repo
// root, the remote, the fake forge and the file the on_event hook appends to.
func bweSetup(t *testing.T) (root, bare string, f *bweFake, events string) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{bweTask: "internal/foo/a.go"}), "max_parallel = 1\n")
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "Base watch",
		schedTask{id: "a", file: "internal/foo/a.go", owns: []string{"internal/foo/**"}}))
	bare = addRemote(t, root)

	f = &bweFake{dir: t.TempDir()}
	green, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "success", Checks: []hook.StatusCheck{}})
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "green.json", string(green)+"\n")
	f.write(t, "state.json", string(green)+"\n")
	// Only the head named in red-head gets the answer in state.json; any other head is green.
	// Every other event (there are no published tasks) is answered with nothing.
	script := `in=$(cat); case "$in" in *'"event":"base-status"'*) ;; *) exit 0;; esac
red=$(cat ` + testenv.Quote(filepath.Join(f.dir, "red-head")) + ` 2>/dev/null)
case "$in" in
  *'"head_sha":"'"$red"'"'*) [ -n "$red" ] && exec cat ` + testenv.Quote(filepath.Join(f.dir, "state.json")) + `;;
esac
exec cat ` + testenv.Quote(filepath.Join(f.dir, "green.json")) + `
`
	testenv.WriteExecutable(t, filepath.Join(f.dir, "status.sh"), []byte(script))
	testenv.WriteExecutable(t, filepath.Join(f.dir, "reach.sh"), []byte("echo internal/foo\n"))

	events = filepath.Join(t.TempDir(), "events.log")
	onEvent := filepath.Join(f.dir, "on_event.sh")
	testenv.WriteExecutable(t, onEvent, []byte("cat >> "+testenv.Quote(events)+"\necho >> "+testenv.Quote(events)+"\n"))

	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	top := fmt.Sprintf("status = %q\nhook_timeout = %q\non_event = %q\nci_reach_cmd = %q\n",
		"sh "+filepath.Join(f.dir, "status.sh"), runwHookTimeout, "sh "+onEvent, "sh "+filepath.Join(f.dir, "reach.sh"))
	if err := os.WriteFile(cfgPath, append([]byte(top), raw...), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, bare, f, events
}

func (f *bweFake) write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// bweFail makes the status hook report CI failed at head, with the failing check and its log.
func (f *bweFake) fail(t *testing.T, head string) {
	t.Helper()
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "failure", URL: bweRunURL,
		Checks: []hook.StatusCheck{{Name: bweCheck, State: "failure", Summary: "FAIL", Log: bweLog}}})
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "state.json", string(b)+"\n")
	f.write(t, "red-head", head)
}

// bweGreen makes the status hook report success for the red head too.
func (f *bweFake) green(t *testing.T) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.dir, "green.json"))
	if err != nil {
		t.Fatal(err)
	}
	f.write(t, "state.json", string(b))
}

// bweKeep runs one keeper pass with injected time.
func bweKeep(t *testing.T, root string) {
	t.Helper()
	cseRun(t, root, "keep", "g1")
}

// bweLand moves the remote's main with a commit pushed from a second clone, as a landed task
// does, and returns the new head.
func bweLand(t *testing.T, bare string) string {
	t.Helper()
	other := filepath.Join(t.TempDir(), "other")
	gitC(t, t.TempDir(), "clone", "-q", "-b", "main", bare, other)
	if err := os.WriteFile(filepath.Join(other, "landed.txt"), []byte("landed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitC(t, other, "add", "landed.txt")
	gitC(t, other, "commit", "-q", "-m", "land a task")
	gitC(t, other, "push", "-q", "origin", "HEAD:main")
	return strings.TrimSpace(gitC(t, other, "rev-parse", "HEAD"))
}

// bweEvents returns the events of kind the store holds.
func bweEvents(t *testing.T, root, kind string) []store.Event {
	t.Helper()
	all, err := openTestStore(t, root).Events(context.Background(), 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []store.Event
	for _, e := range all {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

// bweBaseRedItems returns the base-red items `mill needs --json` lists.
func bweBaseRedItems(t *testing.T, root string) []needs.Item {
	t.Helper()
	r := cseRun(t, root, "needs", "--json")
	var doc struct {
		Items []needs.Item `json:"items"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("mill needs --json printed invalid JSON: %v\n%s", err, r.stdout)
	}
	var out []needs.Item
	for _, it := range doc.Items {
		if it.Kind == needs.KindBaseRed {
			out = append(out, it)
		}
	}
	return out
}

// bweWait returns the wait reason and the wait kind `mill task show --json` gives for id.
func bweWait(t *testing.T, root, id string) (reason, kind string) {
	t.Helper()
	r := cseRun(t, root, "task", "show", id, "--json")
	var v struct {
		Task struct {
			WaitReason string     `json:"wait_reason"`
			Wait       store.Wait `json:"wait"`
		} `json:"task"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &v); err != nil {
		t.Fatalf("mill task show --json printed invalid JSON: %v\n%s", err, r.stdout)
	}
	return v.Task.WaitReason, v.Task.Wait.Kind
}

// bweBaseMessages returns the on_event messages that are about the base branch.
func bweBaseMessages(t *testing.T, events string) []string {
	t.Helper()
	var out []string
	for _, l := range readLines(t, events) {
		if strings.Contains(l, "base-red") || strings.Contains(l, "base branch") {
			out = append(out, l)
		}
	}
	return out
}

func TestBaseWatchRedHeadHoldsTheReachedTaskUntilTheBaseIsGreen(t *testing.T) {
	t.Parallel()
	root, bare, f, events := bweSetup(t)
	s := openTestStore(t, root)
	ctx := context.Background()

	// The first pass reads a green base and delivers what is already pending.
	bweKeep(t, root)
	if got := bweEvents(t, root, "base-red"); len(got) != 0 {
		t.Fatalf("base-red events on a green base = %+v, want none", got)
	}
	before := len(readLines(t, events))

	// A task lands, the base head moves and its CI fails in internal/foo TestBar.
	head := bweLand(t, bare)
	f.fail(t, head)
	bweKeep(t, root)

	red := bweEvents(t, root, "base-red")
	if len(red) != 1 || !strings.Contains(string(red[0].Data), head) {
		t.Fatalf("base-red events after one pass = %+v, want exactly one for %s", red, head)
	}
	items := bweBaseRedItems(t, root)
	if len(items) != 1 {
		t.Fatalf("base-red items = %+v, want one", items)
	}
	for _, want := range []string{"base branch main is red at " + head[:7], "failing check " + bweCheck, "internal/foo TestBar", "run " + bweRunURL} {
		if !strings.Contains(items[0].What, want) {
			t.Errorf("base-red item %q lacks %q", items[0].What, want)
		}
	}
	msgs := readLines(t, events)[before:]
	if n := len(bweBaseMessages(t, events)); len(msgs) != 1 || n != 1 {
		t.Fatalf("on_event messages after the red pass = %q (%d about the base), want exactly one", msgs, n)
	}

	// A second pass at the same red head adds neither an event nor a message.
	bweKeep(t, root)
	if got := bweEvents(t, root, "base-red"); len(got) != 1 {
		t.Errorf("base-red events after a second pass = %d, want 1", len(got))
	}
	if after := readLines(t, events); len(after) != before+1 {
		t.Errorf("on_event lines after a second pass = %q, want only the first message since the green pass", after[before:])
	}
	if got := bweBaseRedItems(t, root); len(got) != 1 {
		t.Errorf("base-red items after a second pass = %+v, want one", got)
	}

	// `mill run` does not start the task that owns the failing package.
	r := startAsyncRun(func(stdout, stderr io.Writer) int {
		return Run(context.Background(), Env{Stdout: stdout, Stderr: stderr, Dir: root,
			SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
			Now: func() time.Time { return time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC) }}, []string{"run", "g1"})
	})
	t.Cleanup(func() {
		// Whatever the test reached, turn the base green so that the run can end.
		f.green(t)
		bweKeep(t, root)
		runwCleanupReceive(t, "mill run to end", runwOutput(r.stdout, r.stderr), r.done)
	})
	waitSched(t, r, bweTask+" to wait for the red base", func() bool {
		_, kind := bweWait(t, root, bweTask)
		return kind == store.WaitBaseRed
	})
	if st, _ := statusOf(t, s, bweTask); st != store.TaskPending {
		t.Fatalf("%s = %s while the base is red, want pending", bweTask, st)
	}
	reason, _ := bweWait(t, root, bweTask)
	for _, want := range []string{head[:7], "internal/foo TestBar", "starts when it is green"} {
		if !strings.Contains(reason, want) {
			t.Errorf("wait reason %q lacks %q", reason, want)
		}
	}
	if tk, _ := s.GetTask(ctx, bweTask); tk.WaitReason != reason {
		t.Errorf("stored wait reason = %q, task show says %q", tk.WaitReason, reason)
	}
	if items := bweBaseRedItems(t, root); len(items) != 1 || !strings.Contains(items[0].Reason, bweTask) {
		t.Errorf("base-red items while %s waits = %+v, want one that holds it", bweTask, items)
	}

	// The hook turns green: the next pass records base-green and the task starts.
	f.green(t)
	bweKeep(t, root)
	if got := bweEvents(t, root, "base-green"); len(got) != 1 {
		t.Errorf("base-green events = %+v, want exactly one", got)
	}
	if got := bweBaseRedItems(t, root); len(got) != 0 {
		t.Errorf("base-red items after the base turned green = %+v, want none", got)
	}
	waitSched(t, r, bweTask+" to start and finish", func() bool {
		st, _ := statusOf(t, s, bweTask)
		return st == store.TaskVerified
	})
	if reason, _ := bweWait(t, root, bweTask); reason != "" {
		t.Errorf("wait reason after the task started = %q, want none", reason)
	}
}
