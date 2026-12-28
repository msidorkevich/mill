package cli

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/project"
)

// deadRunRepo is goalRepo (g1 with pending tasks) with a run lock file holding content that no
// process holds, and a run log with the given content. It returns the repo root and log path.
func deadRunRepo(t *testing.T, lock func(log string) string, log string) (string, string) {
	t.Helper()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	paths := project.PathsAt(root)
	logPath := filepath.Join(t.TempDir(), "run.log")
	if err := os.WriteFile(logPath, []byte(log), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(paths.RunLock, []byte(lock(logPath)), 0o644); err != nil {
		t.Fatal(err)
	}
	return root, logPath
}

func deadLock(extra string) func(string) string {
	return func(log string) string {
		return "4242\n" + extra + "run=r-1\nlog=" + log + "\n"
	}
}

func deadRunItems(t *testing.T, root string) []needs.Item {
	t.Helper()
	r := run(t, root, nil, "needs", "--json", "--goal", "g1")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, r.stdout)
	}
	return doc.Items
}

func TestNeedsDeadRunPrintsStopAndLogTail(t *testing.T) {
	t.Parallel()
	root, _ := deadRunRepo(t, deadLock("goal=g1\n"), "one\ntwo\n\nthree\nfour\nfive\nsix\n\n")
	r := run(t, root, nil, "needs", "--goal", "g1")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.Contains(r.stdout, "run of g1 was interrupted at ") {
		t.Fatalf("no run-stopped line:\n%s", r.stdout)
	}
	if strings.Contains(r.stdout, "(reason:") || strings.Contains(r.stdout, "one") {
		t.Errorf("reason not printed as indented tail of 5 lines:\n%s", r.stdout)
	}
	for _, l := range []string{"two", "three", "four", "five", "six"} {
		if !strings.Contains(r.stdout, "\n         "+l+"\n") && !strings.Contains(r.stdout, "   "+l+"\n") {
			t.Errorf("log line %q missing:\n%s", l, r.stdout)
		}
	}
}

func TestNeedsDeadRunJSONListsRunStoppedWithTail(t *testing.T) {
	t.Parallel()
	root, _ := deadRunRepo(t, deadLock("goal=g1\n"), "alpha\nbeta\n")
	items := deadRunItems(t, root)
	if len(items) != 1 || items[0].Kind != needs.KindRunStopped {
		t.Fatalf("items = %+v, want one run-stopped", items)
	}
	if items[0].Reason != "alpha\nbeta" {
		t.Errorf("reason = %q, want the log tail", items[0].Reason)
	}
}

func TestNeedsDeadRunOfEveryGoalCoversGoal(t *testing.T) {
	t.Parallel()
	root, _ := deadRunRepo(t, deadLock(""), "x\n")
	items := deadRunItems(t, root)
	if len(items) != 1 || items[0].Kind != needs.KindRunStopped {
		t.Fatalf("items = %+v, want one run-stopped", items)
	}
}

func TestNeedsDeadRunOfOtherGoalIsIgnored(t *testing.T) {
	t.Parallel()
	root, _ := deadRunRepo(t, deadLock("goal=g7\n"), "x\n")
	items := deadRunItems(t, root)
	if len(items) != 1 || items[0].Kind != needs.KindRunGoal {
		t.Fatalf("items = %+v, want the run-goal item", items)
	}
}

func TestNeedsDeadTaskRunReportsNothing(t *testing.T) {
	t.Parallel()
	root, _ := deadRunRepo(t, deadLock("task=g1/a\n"), "x\n")
	items := deadRunItems(t, root)
	if len(items) != 1 || items[0].Kind != needs.KindRunGoal {
		t.Fatalf("items = %+v, want the run-goal item", items)
	}
}

func TestNeedsCleanExitLockKeepsWaitForARunItem(t *testing.T) {
	t.Parallel()
	root, _ := deadRunRepo(t, func(string) string { return "" }, "x\n")
	items := deadRunItems(t, root)
	if len(items) != 1 || items[0].Kind != needs.KindRunGoal || !strings.Contains(items[0].What, "wait for a run") {
		t.Fatalf("items = %+v, want the run-goal item", items)
	}
}

func TestNeedsDeadRunStopTimeIsLaterOfLockAndLog(t *testing.T) {
	t.Parallel()
	for _, logLater := range []bool{true, false} {
		root, logPath := deadRunRepo(t, deadLock("goal=g1\n"), "x\n")
		lockTime := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
		logTime := lockTime.Add(-time.Hour)
		if logLater {
			logTime = lockTime.Add(time.Hour)
		}
		if err := os.Chtimes(project.PathsAt(root).RunLock, lockTime, lockTime); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(logPath, logTime, logTime); err != nil {
			t.Fatal(err)
		}
		want := lockTime
		if logLater {
			want = logTime
		}
		items := deadRunItems(t, root)
		if len(items) != 1 || !strings.Contains(items[0].What, "interrupted at "+want.Format("2006-01-02 15:04 UTC")) {
			t.Errorf("logLater=%v: items = %+v, want stop time %s", logLater, items, want)
		}
	}
}

func TestNeedsDeadRunWithMissingLogStillReports(t *testing.T) {
	t.Parallel()
	root, logPath := deadRunRepo(t, deadLock("goal=g1\n"), "x\n")
	if err := os.Remove(logPath); err != nil {
		t.Fatal(err)
	}
	items := deadRunItems(t, root)
	if len(items) != 1 || items[0].Kind != needs.KindRunStopped {
		t.Fatalf("items = %+v, want one run-stopped", items)
	}
}

func TestNeedsDeadRunReadsOnlyEndOfLargeLog(t *testing.T) {
	t.Parallel()
	log := strings.Repeat("filler line\n", 20000) + "last line\n"
	root, _ := deadRunRepo(t, deadLock("goal=g1\n"), log)
	items := deadRunItems(t, root)
	if len(items) != 1 || !strings.HasSuffix(items[0].Reason, "filler line\nlast line") || strings.Count(items[0].Reason, "\n") != 4 {
		t.Fatalf("items = %+v, want a 5 line tail", items)
	}
}

func TestGoalShowSaysRunStoppedAndWhen(t *testing.T) {
	t.Parallel()
	root, _ := deadRunRepo(t, deadLock("goal=g1\n"), "x\n")
	lockTime := time.Date(2026, 3, 1, 10, 0, 0, 0, time.UTC)
	if err := os.Chtimes(project.PathsAt(root).RunLock, lockTime, lockTime); err != nil {
		t.Fatal(err)
	}
	logPath := strings.TrimPrefix(strings.SplitN(mustRead(t, project.PathsAt(root).RunLock), "log=", 2)[1], "")
	logPath = strings.TrimSpace(logPath)
	if err := os.Chtimes(logPath, lockTime, lockTime); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	want := fmt.Sprintf("run of g1 was interrupted at %s (pid 4242)", lockTime.Format("2006-01-02 15:04 UTC"))
	if !strings.Contains(r.stdout, want) {
		t.Errorf("goal show lacks %q:\n%s", want, r.stdout)
	}
}

func mustRead(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
