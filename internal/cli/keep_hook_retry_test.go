package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/keeper"
)

func TestKeepHookRetryPrintsStillFailingThenPROpened(t *testing.T) {
	t.Parallel()
	// While other exists the hook fails with another reason: the publish of g1/a fails
	// differently from its retry, so the retry is not backed off and runs again next pass.
	other := filepath.Join(t.TempDir(), "other")
	root, dir := hookRepo(t, "on_publish = '''if [ -f '"+other+"' ]; then echo other boom; exit 3; fi; SCRIPT; echo https://example.test/pr/9'''\n")
	fail := filepath.Join(dir, "fail")
	for _, f := range []string{fail, other} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	approve(t, root, "g1/a")
	if err := os.Remove(other); err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "keep", "g1")
	want := "retried publish hook for g1/a: still failing: exit 3: boom; run mill hook run g1/a\n"
	if !strings.Contains(r.stdout, want) {
		t.Fatalf("keep output lacks %q:\n%+v", want, r)
	}
	if n := strings.Count(r.stdout, "retried publish hook for g1/a"); n != 1 {
		t.Errorf("%d retry lines for g1/a, want 1:\n%s", n, r.stdout)
	}
	// g1/b was published from the queue in this pass: its hook has just run.
	if strings.Contains(r.stdout, "retried publish hook for g1/b") {
		t.Errorf("keep retried the hook of g1/b in the pass that published it:\n%s", r.stdout)
	}

	if err := os.Remove(fail); err != nil {
		t.Fatal(err)
	}
	r = run(t, root, nil, "keep", "g1")
	if want := "retried publish hook for g1/a: PR opened\n"; !strings.Contains(r.stdout, want) {
		t.Fatalf("keep output lacks %q:\n%+v", want, r)
	}
	if want := "retried publish hook for g1/b: PR opened\n"; !strings.Contains(r.stdout, want) {
		t.Fatalf("keep output lacks %q:\n%+v", want, r)
	}
	r = run(t, root, nil, "needs")
	if strings.Contains(r.stdout, "PR not opened") {
		t.Errorf("needs still shows PR not opened after the retry opened it:\n%s", r.stdout)
	}

	r = run(t, root, nil, "keep", "g1")
	if strings.Contains(r.stdout, "retried publish hook") {
		t.Errorf("keep retried a publish hook that succeeded:\n%s", r.stdout)
	}
}

func TestKeepHookRetrySummaryLines(t *testing.T) {
	t.Parallel()
	var out bytes.Buffer
	printKeep(&out, &keeper.Result{HookRetries: []keeper.HookRetry{
		{TaskID: "g1/a", OK: true, PRURL: "https://example.test/pr/1"},
		{TaskID: "g1/b", Reason: "timed out"},
	}}, keeper.CombinedResult{})
	got := out.String()
	for _, want := range []string{
		"retried publish hook for g1/a: PR opened\n",
		"retried publish hook for g1/b: still failing: timed out; run mill hook run g1/b\n",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("summary lacks %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "Nothing to do.") {
		t.Errorf("summary says nothing to do after retries:\n%s", got)
	}
}
