//go:build e2e

package cli

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/hook"
	"github.com/msidorkevich/mill/internal/keeper"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

const cseTask = "g1/a"

// cseRun runs mill in root with an injected clock and millisecond polls and waits.
func cseRun(t *testing.T, root string, args ...string) result {
	t.Helper()
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	wait := func(ctx context.Context, _ time.Duration) bool { return rwSleep(ctx) }
	r := runEnv(t, root, Env{SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll, EventsPoll: groupBPoll,
		Now: func() time.Time { return now }, KeepWait: wait, MergeWait: wait}, args...)
	if r.code != ExitOK {
		t.Fatalf("mill %s: %+v", strings.Join(args, " "), r)
	}
	return r
}

// cseSetup publishes g1/a, the only task of its goal, to a bare remote through `mill run` with
// publish = auto, ci_fix on and a scripted status hook that reports pending.
func cseSetup(t *testing.T) (root, bare string, s *store.Store, h *ciPollHook) {
	t.Helper()
	root = schedRepoCfg(t, schedScript(map[string]string{cseTask: "a.txt"}), "ci_fix = true\n")
	cfgPath := project.PathsAt(root).Config
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatal(err)
	}
	cfg := strings.Replace(string(raw), `publish = "manual"`, `publish = "auto"`, 1)
	if err := os.WriteFile(cfgPath, []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	approvePlan(t, root, "g1", schedPlan(t, newGates(t), "CI", schedTask{id: "a", file: "a.txt"}))
	bare = addRemote(t, root)
	h = ciPollConfigure(t, root, "1ms")
	cseStatus(t, h, "pending")
	cseRun(t, root, "run", "g1")
	s = openTestStore(t, root)
	return root, bare, s, h
}

// cseStatus makes the status hook report state with checks for g1/a.
func cseStatus(t *testing.T, h *ciPollHook, state string, checks ...hook.StatusCheck) {
	t.Helper()
	if checks == nil {
		checks = []hook.StatusCheck{}
	}
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: state, Checks: checks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, strings.ReplaceAll(cseTask, "/", "_")+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// cseWantStatus fails unless g1/a has status.
func cseWantStatus(t *testing.T, s *store.Store, status string) {
	t.Helper()
	if got, reason := statusOf(t, s, cseTask); got != status {
		t.Fatalf("%s = %s %q, want %s", cseTask, got, reason, status)
	}
}

// cseStatusEvents lists, in order, the statuses of the task-status events of g1/a and the kind
// of each of its ci-fix-started events.
func cseStatusEvents(t *testing.T, s *store.Store) []string {
	t.Helper()
	evs, err := s.TaskEvents(context.Background(), cseTask)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, ev := range evs {
		switch ev.Kind {
		case keeper.CIFixStartedEvent:
			got = append(got, ev.Kind)
		case "task-status":
			var d struct{ Status string }
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				t.Fatal(err)
			}
			got = append(got, d.Status)
		}
	}
	return got
}

// cseColumn is the second field, the status, of the line of out that starts with id.
func cseColumn(t *testing.T, out, id string) string {
	t.Helper()
	for _, l := range strings.Split(out, "\n") {
		if f := strings.Fields(l); len(f) > 1 && f[0] == id {
			return f[1]
		}
	}
	t.Fatalf("no row for %s:\n%s", id, out)
	return ""
}

// cseWantShown fails unless `goal show`, `watch`, `review` and `needs` show g1/a with status,
// the CI state ci in review and the label and what in needs.
func cseWantShown(t *testing.T, root, status, ci, label, what string) {
	t.Helper()
	show := cseRun(t, root, "goal", "show", "g1").stdout
	if got := cseColumn(t, show, "a"); got != status {
		t.Errorf("goal show status = %q, want %q:\n%s", got, status, show)
	}
	watch := cseRun(t, root, "watch", "g1", "--once").stdout
	if want := "goal g1: 1 " + status + "\n"; !strings.HasPrefix(watch, want) {
		t.Errorf("watch does not start with %q:\n%s", want, watch)
	}
	review := cseRun(t, root, "review").stdout
	if got := cseColumn(t, review, cseTask); got != status {
		t.Errorf("review status = %q, want %q:\n%s", got, status, review)
	}
	if got := ciDisplayColumn(t, review, cseTask); got != ci {
		t.Errorf("review CI = %q, want %q:\n%s", got, ci, review)
	}
	needs := cseRun(t, root, "needs").stdout
	if want := cseTask + " no PR yet " + label + " — " + what; !strings.Contains(needs, want) {
		t.Errorf("needs lacks %q:\n%s", want, needs)
	}
}

func TestCIStatusGreenTaskIsShownAndLands(t *testing.T) {
	t.Parallel()
	root, bare, s, h := cseSetup(t)
	sha := ciPollPublishedSHA(t, s, cseTask)

	cseRun(t, root, "keep", "g1")
	cseWantStatus(t, s, store.TaskPublished)
	cseWantShown(t, root, store.TaskPublished, "pending", "CI running", "waiting: CI running at ")

	cseStatus(t, h, "success")
	cseRun(t, root, "keep", "g1")
	cseWantStatus(t, s, store.TaskMergeable)
	// The keeper marked the green PR ready after the hook's status, so it is not a draft and
	// waits only for the forge's mergeable state, which the scripted hook never reports.
	cseWantShown(t, root, store.TaskMergeable, "success", "ci-green", "waiting: forge has not reported mergeable")
	if got := cseStatusEvents(t, s); len(got) == 0 || got[len(got)-1] != store.TaskMergeable {
		t.Errorf("status events = %v, want the last to be %s", got, store.TaskMergeable)
	}

	gitC(t, root, "push", "-q", "origin", sha+":refs/heads/main")
	if got := remoteRefs(t, bare)["refs/heads/main"]; got != sha {
		t.Fatalf("remote main = %s, want the published commit %s", got, sha)
	}
	cseRun(t, root, "keep", "g1")
	cseWantStatus(t, s, store.TaskLanded)
}

func TestCIStatusRedTaskIsSentBackFixedAndTurnsGreen(t *testing.T) {
	t.Parallel()
	root, bare, s, h := cseSetup(t)
	old := ciPollPublishedSHA(t, s, cseTask)

	const excerpt = "a_test.go:7: want fixed, got x"
	cseStatus(t, h, "failure", hook.StatusCheck{Name: "unit-linux", State: "failure", Summary: excerpt})
	cseRun(t, root, "keep", "g1")
	// The one pass recorded the failure, made the task ci-red and sent it back.
	cseWantStatus(t, s, store.TaskPending)
	events := cseStatusEvents(t, s)
	red, sent := slices.Index(events, store.TaskCIRed), slices.Index(events, keeper.CIFixStartedEvent)
	if red < 0 || sent < red {
		t.Errorf("events = %v, want %s and then %s", events, store.TaskCIRed, keeper.CIFixStartedEvent)
	}
	rsbWantSentBack(t, s, cseTask, old, "unit-linux")
	needs := cseRun(t, root, "needs").stdout
	if want := "reason: CI failed at " + old[:8] + ": unit-linux"; !strings.Contains(needs, cseTask) || !strings.Contains(needs, want) {
		t.Errorf("needs lacks %s with %q:\n%s", cseTask, want, needs)
	}

	// The next run plays this script from its first step.
	promptPath := filepath.Join(t.TempDir(), "prompt.md")
	saveTo, err := json.Marshal(promptPath)
	if err != nil {
		t.Fatal(err)
	}
	script := `{"tasks": {"` + cseTask + `": {
  "implementer": [{"save_prompt": ` + string(saveTo) + `, "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"a.txt": "fixed\n"}}],
  "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}}}`
	if err := os.WriteFile(filepath.Join(root, "script.json"), []byte(script), 0o644); err != nil {
		t.Fatal(err)
	}
	cseStatus(t, h, "pending") // CI has not finished for the head the run publishes
	cseRun(t, root, "run", "g1")

	prompt, err := os.ReadFile(promptPath)
	if err != nil {
		t.Fatalf("no implementer attempt started: %v", err)
	}
	for _, want := range []string{"unit-linux", excerpt} {
		if !strings.Contains(string(prompt), want) {
			t.Errorf("implementer prompt lacks %q:\n%s", want, prompt)
		}
	}
	cseWantStatus(t, s, store.TaskPublished)
	fixed := ciPollPublishedSHA(t, s, cseTask)
	if fixed == old {
		t.Fatalf("published head is still %s, want a new one", old)
	}
	if got := remoteRefs(t, bare)["refs/heads/review/g1/a"]; got != fixed {
		t.Errorf("review branch = %s, want %s", got, fixed)
	}
	if got := gitC(t, bare, "show", fixed+":a.txt"); got != "fixed" {
		t.Errorf("a.txt on the review branch = %q, want fixed", got)
	}

	cseStatus(t, h, "success")
	cseRun(t, root, "keep", "g1")
	cseWantStatus(t, s, store.TaskMergeable)
	if n := rsbStarted(t, s, cseTask); n != 1 {
		t.Errorf("%s has %d %s events, want 1", cseTask, n, keeper.CIFixStartedEvent)
	}
}
