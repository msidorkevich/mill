package skiptest

import (
	"encoding/json"
	"reflect"
	"testing"
)

func reportSkipped() []Skipped {
	return []Skipped{
		{Package: "pkg/a", Name: "TestSlow", Output: "    a_test.go:6: slow path\n"},
		{Package: "pkg/b", Name: "TestFlaky", Output: "    flaky_test.go:12: flaky on CI\n"},
	}
}

func TestReportNameMatchesFileAndLine(t *testing.T) {
	skips := []Skip{{File: "pkg/a/a_test.go", Line: 6, Reason: "unrelated"}}
	got := Name(skips, reportSkipped())
	if got[0].Test != "TestSlow" {
		t.Fatalf("Test = %q, want TestSlow", got[0].Test)
	}
}

func TestReportNameMatchesLineNotPrefixOfLine(t *testing.T) {
	skips := []Skip{{File: "pkg/a/a_test.go", Line: 60, Reason: ""}}
	got := Name(skips, reportSkipped())
	if got[0].Test != "" {
		t.Fatalf("Test = %q, want empty: a_test.go:6: must not match line 60", got[0].Test)
	}
}

func TestReportNameIgnoresSuffixCollidingFile(t *testing.T) {
	skipped := []Skipped{
		{Name: "TestGate", Output: "    gate_report_test.go:6: gate\n"},
		{Name: "TestReport", Output: "    report_test.go:6: report\n"},
	}
	skips := []Skip{{File: "pkg/a/report_test.go", Line: 6}}
	got := Name(skips, skipped)
	if got[0].Test != "TestReport" {
		t.Fatalf("Test = %q, want TestReport", got[0].Test)
	}
}

func TestReportNameLeavesOnlyCollidingFileUnnamed(t *testing.T) {
	skipped := []Skipped{{Name: "TestData", Output: "    data_a_test.go:6: data\n"}}
	skips := []Skip{{File: "pkg/a/a_test.go", Line: 6, Reason: "why"}}
	got := Name(skips, skipped)
	if got[0].Test != "" {
		t.Fatalf("Test = %q, want empty: data_a_test.go is not a_test.go", got[0].Test)
	}
}

func TestReportNameMatchesFileAtStartOrAfterPath(t *testing.T) {
	for _, output := range []string{"a_test.go:6: why\n", "    pkg/a/a_test.go:6: why\n", "=== RUN\na_test.go:6: why\n"} {
		got := Name([]Skip{{File: "pkg/a/a_test.go", Line: 6}}, []Skipped{{Name: "TestA", Output: output}})
		if got[0].Test != "TestA" {
			t.Errorf("output %q: Test = %q, want TestA", output, got[0].Test)
		}
	}
}

func TestReportNameMatchesUniqueReason(t *testing.T) {
	skips := []Skip{{File: "pkg/c/c_test.go", Line: 3, Reason: "flaky on CI"}}
	got := Name(skips, reportSkipped())
	if got[0].Test != "TestFlaky" {
		t.Fatalf("Test = %q, want TestFlaky", got[0].Test)
	}
}

func TestReportNameLeavesAmbiguousReasonUnnamed(t *testing.T) {
	skipped := []Skipped{
		{Name: "TestOne", Output: "one_test.go:1: same reason\n"},
		{Name: "TestTwo", Output: "two_test.go:1: same reason\n"},
	}
	skips := []Skip{{File: "x_test.go", Line: 9, Reason: "same reason"}}
	got := Name(skips, skipped)
	if got[0].Test != "" {
		t.Fatalf("Test = %q, want empty for a reason matched by two tests", got[0].Test)
	}
}

func TestReportNameNoMatchKeepsSkipUnchanged(t *testing.T) {
	skips := []Skip{{File: "pkg/c/c_test.go", Line: 3, Reason: "nothing says this"}}
	got := Name(skips, reportSkipped())
	if !reflect.DeepEqual(got, skips) {
		t.Fatalf("Name() = %+v, want %+v", got, skips)
	}
}

func TestReportNameEmptySkippedReturnsSkipsUnchanged(t *testing.T) {
	skips := []Skip{{File: "pkg/a/a_test.go", Line: 6, Reason: "why"}}
	got := Name(skips, nil)
	if !reflect.DeepEqual(got, skips) {
		t.Fatalf("Name() = %+v, want %+v", got, skips)
	}
}

func TestReportNameDoesNotModifyInput(t *testing.T) {
	skips := []Skip{{File: "pkg/a/a_test.go", Line: 6, Reason: "why"}}
	Name(skips, reportSkipped())
	if skips[0].Test != "" {
		t.Fatalf("input Skip was modified: Test = %q", skips[0].Test)
	}
}

func TestReportSkipJSONOmitsEmptyTest(t *testing.T) {
	b, err := json.Marshal(Skip{File: "a_test.go", Line: 4, Reason: "why"})
	if err != nil {
		t.Fatal(err)
	}
	want := `{"file":"a_test.go","line":4,"reason":"why"}`
	if string(b) != want {
		t.Fatalf("json = %s, want %s", b, want)
	}
}
