package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/sendback"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// rwsFinding is the finding the CI send-back gives g2/a.
const rwsFinding = "go test ./... fails in TestWatched"

// rwsSetup makes a repo with publish = "auto" and a bare remote where goals g1 (the fan-in
// plan) and g2 (rwPlan) ran and are published, and g3 (waSecondPlan) is approved but never
// ran. g2/a has a second implementer attempt, which saves its prompt to the returned file.
func rwsSetup(t *testing.T) (root, promptFile string) {
	t.Helper()
	promptFile = filepath.Join(t.TempDir(), "prompt.txt")
	// Each mill process starts the fake script over: the run under test gives g2/a step 0 again.
	g2a := `{"implementer": [{"save_prompt": "` + promptFile + `", "output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w\n"}}],
	 "verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}}]}`
	script := `{"tasks": {
  "g1/a": ` + taskSteps(`{"a.txt": "a\n"}`) + `,
  "g1/b": ` + taskSteps(`{"b.txt": "b\n"}`) + `,
  "g1/c": ` + taskSteps(`{"c.txt": "c\n"}`) + `,
  "g2/a": ` + g2a + `,
  "g3/a": ` + taskSteps(`{"v.txt": "v\n"}`) + `}}`
	root = goalRepo(t, script, "publish = \"auto\"\n")
	for _, p := range []string{rwPlan, waSecondPlan} {
		if r := run(t, root, nil, "plan", "--file", writePlan(t, p)); r.code != ExitOK {
			t.Fatalf("plan: %+v", r)
		}
	}
	addRemote(t, root)
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve g2: %+v", r)
	}
	for _, g := range []string{"g1", "g2"} {
		if r := rwRun(t, context.Background(), root, nil, "run", g, "--no-watch"); r.code != ExitOK {
			t.Fatalf("run %s: %+v", g, r)
		}
	}
	for _, id := range []string{"g1/a", "g2/a"} {
		if st := waTaskStatus(t, root, id); st != store.TaskPublished {
			t.Fatalf("%s is %s after the run, want published", id, st)
		}
	}
	// The prompt of g2/a's first attempt: the file appears again only with its next attempt.
	if err := os.Remove(promptFile); err != nil {
		t.Fatal(err)
	}
	return root, promptFile
}

// rwsSendBack sends g2/a back to pending with rwsFinding, as the keeper does when its CI fails
// (KP7a).
func rwsSendBack(t *testing.T, s *store.Store) {
	t.Helper()
	res, err := sendback.Send(context.Background(), sendback.Options{Store: s, TaskID: "g2/a",
		Findings: []prompt.Finding{{Source: "ci", Issue: rwsFinding}}, Reason: "CI failed",
		Origin: store.OpOriginAuto, Command: "keep", Out: io.Discard})
	if err != nil || !res.Sent {
		t.Errorf("send back g2/a: %+v, %v", res, err)
	}
}

// rwsRunSendBack starts `mill run` with args, sends g2/a back on the run's first keep wait and
// waits, with the run's end as the end signal, until g2/a is published again. It then stops
// the run and returns its result.
func rwsRunSendBack(t *testing.T, root, promptFile string, args ...string) result {
	t.Helper()
	s := openTestStore(t, root)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sent := make(chan struct{})
	waits := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		if waits++; waits == 1 {
			rwsSendBack(t, s)
			close(sent)
		}
		return rwSleep(ctx)
	}
	done := make(chan struct{})
	results := make(chan result, 1)
	go func() {
		defer close(done)
		results <- rwRun(t, ctx, root, wait, args...)
	}()
	defer func() {
		if t.Failed() {
			cancel()
			r := testenv.Receive(t, "the result of mill run", results)
			st, phase := statusOf(t, s, "g2/a")
			t.Logf("g2/a = %s (%s)\nstdout: %s\nstderr: %s", st, phase, r.stdout, r.stderr)
		}
	}()
	end := testenv.End{What: "mill run returned", C: done}
	testenv.ReceiveUntil(t, "the send-back of g2/a", sent, end)
	testenv.EventuallyUntil(t, "g2/a implemented again and published", func() bool {
		if _, err := os.Stat(promptFile); err != nil {
			return false
		}
		st, _ := statusOf(t, s, "g2/a")
		return st == store.TaskPublished
	}, end)
	cancel()
	return testenv.Receive(t, "the result of mill run", results)
}

// rwsCheck asserts that g2/a ran again with the finding and ended published and, unless wantG3
// is "", that g3/a, in a goal the run neither covers nor watches, has status wantG3.
func rwsCheck(t *testing.T, root, promptFile string, r result, wantG3 string) {
	t.Helper()
	p, err := os.ReadFile(promptFile)
	if err != nil {
		t.Fatalf("read the prompt of g2/a's second attempt: %v", err)
	}
	if !strings.Contains(string(p), rwsFinding) {
		t.Errorf("the second attempt of g2/a did not receive the finding %q:\n%s", rwsFinding, p)
	}
	if st := waTaskStatus(t, root, "g2/a"); st != store.TaskPublished {
		t.Errorf("g2/a = %s, want published\n%s", st, r.stdout)
	}
	if wantG3 != "" {
		if st := waTaskStatus(t, root, "g3/a"); st != wantG3 {
			t.Errorf("g3/a = %s, want %s\n%s", st, wantG3, r.stdout)
		}
	}
	if !strings.Contains(r.stdout, "Goal g2 has new tasks; running them.") {
		t.Errorf("output does not say the run runs g2's sent-back task:\n%s\nstderr: %s", r.stdout, r.stderr)
	}
}

func TestRunWatchSendBackRunsTaskOfWatchedVerifiedGoal(t *testing.T) {
	t.Parallel()
	root, promptFile := rwsSetup(t)
	if r := run(t, root, nil, "plan", "approve", "g3"); r.code != ExitOK {
		t.Fatalf("approve g3: %+v", r)
	}
	r := rwsRunSendBack(t, root, promptFile, "run", "g1")
	// g3 was approved before the run of g1 started: only a request takes it into the run.
	rwsCheck(t, root, promptFile, r, store.TaskPending)
}

func TestRunWatchSendBackRunsTaskInRunOfEveryGoal(t *testing.T) {
	t.Parallel()
	root, promptFile := rwsSetup(t)
	r := rwsRunSendBack(t, root, promptFile, "run")
	// g3 is a draft, with no tasks in the store yet: neither scheduled nor watched.
	rwsCheck(t, root, promptFile, r, "")
}
