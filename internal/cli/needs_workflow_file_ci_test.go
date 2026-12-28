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
	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	nwfCheck  = ".github/workflows/check.yml"
	nwfRunURL = "https://github.com/o/r/actions/runs/42"
	// nwfSumm is the summary hooks/github/pr.sh gives the check of a run that failed without jobs.
	nwfSumm = "the workflow run failed without any job: " + nwfCheck +
		" likely has a workflow file issue (invalid YAML or workflow syntax); run actionlint on it"
)

// nwfStatus makes the fake status hook print the document a run that failed without jobs
// produces: state failure, one check named after the workflow file with the run URL and the
// workflow-file summary, and no log. As in the hook's document, the top-level url is the PR URL
// and only the check carries the run URL.
func nwfStatus(t *testing.T, h *ciPollHook) {
	t.Helper()
	b, err := json.Marshal(hook.Status{Schema: hook.StatusSchema, State: "failure", URL: ciE2EURL,
		Checks: []hook.StatusCheck{{Name: nwfCheck, State: "failure", URL: nwfRunURL, Summary: nwfSumm}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(h.dir, strings.ReplaceAll(ciE2ETask, "/", "_")+".json"), b, 0o644); err != nil {
		t.Fatal(err)
	}
}

// nwfNoRunning fails unless out names the workflow file and never says CI is running.
func nwfNoRunning(t *testing.T, what, out string) {
	t.Helper()
	if !strings.Contains(out, nwfCheck) {
		t.Errorf("%s does not name %s:\n%s", what, nwfCheck, out)
	}
	if strings.Contains(out, "CI running") {
		t.Errorf("%s shows CI running for a failed workflow file:\n%s", what, out)
	}
}

func TestNeedsWorkflowFileCIShowsAsFailedCINotRunning(t *testing.T) {
	t.Parallel()
	root, _, h := ciE2ESetup(t)
	s := openTestStore(t, root)
	sha := ciPollPublishedSHA(t, s, ciE2ETask)
	nwfStatus(t, h)

	// One keeper pass (a watch interrupted after its first pass) records the failure. The CI
	// poll loop of the watch never polls: its wait blocks until the watch ends, so only the
	// keeper pass acts, however slow the machine is.
	ctx, cancel := context.WithTimeout(context.Background(), testenv.HangLimit(t))
	defer cancel()
	passes := 0
	wait := func(ctx context.Context, _ time.Duration) bool {
		passes++
		cancel()
		return false
	}
	idle := func(ctx context.Context, _ time.Duration) bool { <-ctx.Done(); return false }
	var out, errb bytes.Buffer
	env := Env{Stdout: &out, Stderr: &errb, Dir: root, KeepWait: wait, MergeWait: idle,
		SchedulerPoll: groupBPoll, TaskRunPoll: groupBPoll}
	if code := Run(ctx, env, []string{"keep", "g1", "--watch", "--interval", keepMinInterval.String()}); code != ExitOK || passes != 1 {
		t.Fatalf("keep --watch = %d after %d passes\nstdout:\n%s\nstderr:\n%s", code, passes, &out, &errb)
	}
	if !strings.Contains(out.String(), nwfCheck) {
		t.Errorf("keeper output does not name %s:\n%s", nwfCheck, &out)
	}

	rsbWantSentBack(t, s, ciE2ETask, sha, nwfCheck)

	show := run(t, root, nil, "task", "show", ciE2ETask)
	if show.code != ExitOK {
		t.Fatalf("task show: %+v", show)
	}
	nwfNoRunning(t, "task show", show.stdout)
	if !strings.Contains(show.stdout, "state  failure") {
		t.Errorf("task show does not report the failed CI state:\n%s", show.stdout)
	}

	needs := run(t, root, nil, "needs", "--all")
	if needs.code != ExitOK {
		t.Fatalf("needs --all: %+v", needs)
	}
	if strings.Contains(needs.stdout, "CI running") {
		t.Errorf("needs shows CI running for a failed workflow file:\n%s", needs.stdout)
	}
	want := ciE2ETask + " no PR yet — retry with the findings, or drop (reason: CI failed at "
	if !strings.Contains(needs.stdout, want) {
		t.Errorf("needs --all lacks %q:\n%s", want, needs.stdout)
	}
	nwfNoRunning(t, "needs --all", needs.stdout)
}
