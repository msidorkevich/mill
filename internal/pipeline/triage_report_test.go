package pipeline

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// triageReportFail is a shell line that reports the failing tests and exits 1. As text it
// prints go test output; as a report it prints only dots and writes the equivalent
// go test -json into $MILL_TEST_REPORT_DIR. Each test's output is "<test> broke", marked
// with where it came from by the test file's name.
func triageReportFail(t *testing.T, report bool, tests ...string) string {
	t.Helper()
	if !report {
		var b strings.Builder
		for _, x := range tests {
			b.WriteString(fail(x))
		}
		return b.String() + goFailFooter
	}
	var b strings.Builder
	event := func(action, test, output string) {
		ev := map[string]string{"Action": action, "Package": "x/pkg"}
		if test != "" {
			ev["Test"] = test
		}
		if output != "" {
			ev["Output"] = output
		}
		line, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintf(&b, "%s\n", line)
	}
	for _, x := range tests {
		event("run", x, "")
		event("output", x, "    report_test.go:1: "+x+" broke\n")
		event("fail", x, "")
	}
	event("fail", "", "")
	return "cat > \"$MILL_TEST_REPORT_DIR/go.json\" <<'REPORT'\n" + b.String() + "REPORT\necho ...; exit 1\n"
}

// triageReportRun runs task id with a gate script until it ends, with millisecond reaping.
func triageReportRun(t *testing.T, id, body string, script runner.Script, base bool) (*env, string, Outcome) {
	t.Helper()
	cmd := goGateScript(t, body)
	tweak := checkBase
	if !base {
		tweak = nil
	}
	e := setup(t, cmd, script, tweak)
	e.p.ReapGrace, e.p.ReapPoll = 50*time.Millisecond, 5*time.Millisecond
	e.task(t, id)
	return e, cmd, e.run(t, id)
}

// triageReportFinding returns the second implementer prompt, which carries the findings of
// the first attempt, after checking where the excerpt in it came from.
func triageReportFinding(t *testing.T, e *env, id string, report bool) string {
	t.Helper()
	ip := prompts(e.fake, runner.RoleImplementer)
	if len(ip) != 2 {
		t.Fatalf("implementer ran %d time(s), want 2\n%s%s", len(ip), e.out, gateLogs(t, e, id))
	}
	from, notFrom := "x_test.go:1: TestA broke", "report_test.go"
	if report {
		from, notFrom = "report_test.go:1: TestA broke", "x_test.go"
	}
	if !strings.Contains(ip[1], "Output of those tests:") || !strings.Contains(ip[1], from) || strings.Contains(ip[1], notFrom) {
		t.Fatalf("report=%v: excerpt should contain %q:\n%s", report, from, ip[1])
	}
	return ip[1]
}

func TestTriageReportFindingsNameTheSameTestsAsText(t *testing.T) {
	t.Parallel()
	var compared []any
	for _, report := range []bool{false, true} {
		// TestA fails only with the task's "bad" change, TestFlakyB on the starting point too.
		body := "l=; read -r l 2>/dev/null < hello.txt\n" +
			"[ \"$l\" = fixed ] && exit 0\n" +
			"if [ \"$l\" = bad ]; then\n" + triageReportFail(t, report, "TestA", "TestFlakyB") + "fi\n" +
			triageReportFail(t, report, "TestFlakyB")
		e, cmd, out := triageReportRun(t, "headonly", body, runner.Script{
			runner.RoleImplementer: {impl(map[string]string{"hello.txt": "bad\n"}), impl(map[string]string{"hello.txt": "fixed\n"})},
			runner.RoleVerifier:    {verdict("pass")},
		}, true)
		if out.Status != store.TaskVerified || out.Attempts != 2 {
			t.Fatalf("report=%v: outcome = %+v\n%s%s", report, out, e.out, gateLogs(t, e, "headonly"))
		}
		p := triageReportFinding(t, e, "headonly", report)
		for _, want := range []string{
			"failing only on the task's head: TestA. They pass",
			"not your fault; do not try to fix them: TestFlakyB.",
		} {
			if !strings.Contains(p, want) {
				t.Errorf("report=%v: prompt lacks %q:\n%s", report, want, p)
			}
		}
		if strings.Contains(p, "TestFlakyB broke") {
			t.Errorf("report=%v: excerpt has a test failing on the starting point:\n%s", report, p)
		}
		evs := e.events(t, "headonly", "gate-base-compared")
		if len(evs) != 1 {
			t.Fatalf("report=%v: gate-base-compared events = %v", report, evs)
		}
		tests, _ := evs[0]["tests"].(map[string]any)
		if tests[cmd] == nil {
			t.Fatalf("report=%v: no tests for %q in %v", report, cmd, evs[0])
		}
		compared = append(compared, tests[cmd])
	}
	if !reflect.DeepEqual(compared[0], compared[1]) {
		t.Errorf("gate-base-compared tests: text %v, report %v", compared[0], compared[1])
	}
}

func TestTriageReportBaseFailingListsTheSameTestsAsText(t *testing.T) {
	t.Parallel()
	var failing []any
	for _, report := range []bool{false, true} {
		e, cmd, out := triageReportRun(t, "same", triageReportFail(t, report, "TestB"), runner.Script{
			runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n"})},
		}, true)
		if out.Status != store.TaskBlocked || out.Attempts != 1 {
			t.Fatalf("report=%v: outcome = %+v\n%s%s", report, out, e.out, gateLogs(t, e, "same"))
		}
		evs := e.events(t, "same", "gate-base-failing")
		if len(evs) != 1 {
			t.Fatalf("report=%v: gate-base-failing events = %v", report, evs)
		}
		tests, _ := evs[0]["tests"].(map[string]any)
		if tests[cmd] == nil {
			t.Fatalf("report=%v: no tests for %q in %v", report, cmd, evs[0])
		}
		failing = append(failing, tests[cmd])
	}
	if !reflect.DeepEqual(failing[0], failing[1]) {
		t.Errorf("gate-base-failing tests: text %v, report %v", failing[0], failing[1])
	}
}

func TestTriageReportRealTestFindingMatchesText(t *testing.T) {
	t.Parallel()
	for _, report := range []bool{false, true} {
		// Runs 1 and 2 fail on different tests; TestA fails again in run 3.
		count := filepath.Join(t.TempDir(), "count")
		body := "l=; read -r l 2>/dev/null < hello.txt\n" +
			"[ \"$l\" = fixed ] && exit 0\n" +
			"echo x >> '" + count + "'; n=0; while read -r _; do n=$((n+1)); done < '" + count + "'\n" +
			"if [ $n = 2 ]; then\n" + triageReportFail(t, report, "TestB") + "fi\n" +
			triageReportFail(t, report, "TestA")
		e, _, out := triageReportRun(t, "real", body, runner.Script{
			runner.RoleImplementer: {impl(map[string]string{"hello.txt": "bad\n"}), impl(map[string]string{"hello.txt": "fixed\n"})},
			runner.RoleVerifier:    {verdict("pass")},
		}, false)
		if out.Status != store.TaskVerified || out.Attempts != 2 {
			t.Fatalf("report=%v: outcome = %+v\n%s%s", report, out, e.out, gateLogs(t, e, "real"))
		}
		p := triageReportFinding(t, e, "real", report)
		if !strings.Contains(p, "failed with these tests failing in two of three runs: TestA.") || strings.Contains(p, "TestB") {
			t.Errorf("report=%v: prompt:\n%s", report, p)
		}
	}
}

func TestTriageReportExcerptIsCappedAndFallsBackToTail(t *testing.T) {
	t.Parallel()
	// TestLong's output has 100 lines; TestQuiet's report has none.
	long := `i=0; out=; while [ $i -lt 100 ]; do i=$((i+1)); out="${out}line $i\\n"; done
printf '{"Action":"output","Package":"x/pkg","Test":"TestLong","Output":"%s"}\n{"Action":"fail","Package":"x/pkg","Test":"TestLong"}\n' "$out" > "$MILL_TEST_REPORT_DIR/go.json"
echo ...; exit 1
`
	quiet := `printf '{"Action":"fail","Package":"x/pkg","Test":"TestQuiet"}\n' > "$MILL_TEST_REPORT_DIR/go.json"; echo last words; exit 1
`
	for _, c := range []struct {
		name, fail string
		want       []string
		not        string
	}{
		{"long", long, []string{"Output of those tests:", "line 59\n", "... (41 lines cut)"}, "line 60\n"},
		{"quiet", quiet, []string{"Output (last lines):", "last words"}, "Output of those tests:"},
	} {
		// The starting point fails TestOther, so the commands are compared test by test.
		body := "l=; read -r l 2>/dev/null < hello.txt\n" +
			"[ \"$l\" = fixed ] && exit 0\n" +
			"if [ \"$l\" = bad ]; then\n" + c.fail + "fi\n" +
			triageReportFail(t, true, "TestOther")
		e, _, out := triageReportRun(t, c.name, body, runner.Script{
			runner.RoleImplementer: {impl(map[string]string{"hello.txt": "bad\n"}), impl(map[string]string{"hello.txt": "fixed\n"})},
			runner.RoleVerifier:    {verdict("pass")},
		}, true)
		ip := prompts(e.fake, runner.RoleImplementer)
		if out.Status != store.TaskVerified || len(ip) != 2 {
			t.Fatalf("%s: outcome = %+v\n%s%s", c.name, out, e.out, gateLogs(t, e, c.name))
		}
		// indent prefixes every line, so compare without the indentation.
		var lines []string
		for _, l := range strings.Split(ip[1], "\n") {
			lines = append(lines, strings.TrimSpace(l))
		}
		p := strings.Join(lines, "\n")
		for _, want := range c.want {
			if !strings.Contains(p, want) {
				t.Errorf("%s: prompt lacks %q:\n%s", c.name, want, ip[1])
			}
		}
		if strings.Contains(p, c.not) {
			t.Errorf("%s: prompt should not contain %q:\n%s", c.name, c.not, ip[1])
		}
	}
}
