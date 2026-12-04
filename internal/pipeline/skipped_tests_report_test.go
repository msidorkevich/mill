package pipeline

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/skiptest"
	"github.com/msidorkevich/mill/internal/store"
)

// skipReportStream is the go test -json output for the two tests skipReportRun adds.
const skipReportStream = `{"Action":"output","Package":"x","Test":"TestHello","Output":"    hello_test.go:6: later\n"}
{"Action":"skip","Package":"x","Test":"TestHello"}
{"Action":"output","Package":"x","Test":"TestBye","Output":"    hello_test.go:10: never\n"}
{"Action":"skip","Package":"x","Test":"TestBye"}
`

// skipReportRun verifies a task that adds two t.Skip calls, with checks as the task's own
// gate commands, and returns the data of its one skipped-tests event without the head,
// which it checks against the verified one.
func skipReportRun(t *testing.T, checks ...string) map[string]any {
	t.Helper()
	src := "package x\n\nimport \"testing\"\n\nfunc TestHello(t *testing.T) {\n\tt.Skip(\"later\")\n}\n\nfunc TestBye(t *testing.T) {\n\tt.Skip(\"never\")\n}\n"
	e := setup(t, `grep -q hello hello.txt`, runner.Script{
		runner.RoleImplementer: {impl(map[string]string{"hello.txt": "hello\n", "x/hello_test.go": src})},
		runner.RoleVerifier:    {verdict("pass")},
	}, skipPatGo)
	e.task(t, "hello", checks...)
	out := e.run(t, "hello")
	if out.Status != store.TaskVerified {
		t.Fatalf("outcome = %+v\n%s", out, e.out)
	}
	evs := skippedTestsEvents(t, e, "hello")
	if len(evs) != 1 || evs[0].Kind != SkippedTestsEvent {
		t.Fatalf("skipped-tests events = %+v, want one", evs)
	}
	var data map[string]any
	if err := json.Unmarshal(evs[0].Data, &data); err != nil {
		t.Fatal(err)
	}
	if data["head"] != out.HeadSHA {
		t.Fatalf("head = %v, want %s", data["head"], out.HeadSHA)
	}
	delete(data, "head")
	return data
}

// skipReportData is the expected event data, without the head, for the given skips.
func skipReportData(t *testing.T, skips ...skiptest.Skip) map[string]any {
	t.Helper()
	b, err := json.Marshal(map[string]any{"attempt": 1, "skips": skips})
	if err != nil {
		t.Fatal(err)
	}
	var data map[string]any
	if err := json.Unmarshal(b, &data); err != nil {
		t.Fatal(err)
	}
	return data
}

func TestSkippedTestsNamedFromGateReport(t *testing.T) {
	t.Parallel()
	// The report comes from a task check, not the first gate command.
	got := skipReportRun(t, "cat > \"$MILL_TEST_REPORT_DIR/go.json\" <<'EOF'\n"+skipReportStream+"EOF")
	want := skipReportData(t,
		skiptest.Skip{File: "x/hello_test.go", Line: 6, Reason: "later", Test: "TestHello"},
		skiptest.Skip{File: "x/hello_test.go", Line: 10, Reason: "never", Test: "TestBye"})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("event data = %v, want %v", got, want)
	}
}

func TestSkippedTestsUnnamedWithTextOnlyGate(t *testing.T) {
	t.Parallel()
	// The same output, only printed: no report file, so no names.
	got := skipReportRun(t, "cat <<'EOF'\n"+skipReportStream+"EOF")
	want := skipReportData(t,
		skiptest.Skip{File: "x/hello_test.go", Line: 6, Reason: "later"},
		skiptest.Skip{File: "x/hello_test.go", Line: 10, Reason: "never"})
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("event data = %v, want %v", got, want)
	}
}
