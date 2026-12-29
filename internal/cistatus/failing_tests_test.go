package cistatus

import (
	"os"
	"slices"
	"testing"
)

func TestFailingTestsFormats(t *testing.T) {
	cases := []struct {
		name      string
		log       string
		want      []FailedTest
		wantNamed bool
	}{
		{
			name: "go test text output with subtests",
			log:  "--- FAIL: TestB (0.00s)\n    --- FAIL: TestB/sub_case (0.00s)\n--- FAIL: TestA (0.01s)\nFAIL\nFAIL\texample.com/m/a\t0.02s\nok  \texample.com/m/b\t0.01s\n",
			want: []FailedTest{
				{"example.com/m/a", "TestA"}, {"example.com/m/a", "TestB"}, {"example.com/m/a", "TestB/sub_case"},
			},
			wantNamed: true,
		},
		{
			name: "gotestsum summary",
			log:  "=== FAIL: internal/x TestZ (0.00s)\n=== FAIL: internal/x TestY/sub (re-run 1) (0.00s)\n=== FAIL: internal/a TestQ (0.10s)\nFAIL\tinternal/x\t0.1s\n",
			want: []FailedTest{
				{"internal/a", "TestQ"}, {"internal/x", "TestY/sub"}, {"internal/x", "TestZ"},
			},
			wantNamed: true,
		},
		{
			name: "test timeout panic",
			log:  "panic: test timed out after 10m0s\n\trunning tests:\n\t\tTestSlow (9m59s)\n\t\tTestSlow/part (9m59s)\n\ngoroutine 1 [running]:\nFAIL\texample.com/m/slow\t600.01s\n",
			want: []FailedTest{
				{"example.com/m/slow", "TestSlow"}, {"example.com/m/slow", "TestSlow/part"},
			},
			wantNamed: true,
		},
		{
			name: "mixed log is de-duplicated and sorted",
			log: "=== FAIL: example.com/m/b TestB (0.00s)\n--- FAIL: TestB (0.00s)\nFAIL\nFAIL\texample.com/m/b\t0.1s\n" +
				"panic: test timed out after 1m0s\n\trunning tests:\n\t\tTestHang (1m0s)\nFAIL\texample.com/m/a\t60s\n",
			want:      []FailedTest{{"example.com/m/a", "TestHang"}, {"example.com/m/b", "TestB"}},
			wantNamed: true,
		},
		{
			name:      "build failure names no test",
			log:       "# example.com/m/c\nc.go:3:1: syntax error\nFAIL\texample.com/m/c [build failed]\n",
			wantNamed: false,
		},
		{
			name: "build failure beside a named failure",
			log:  "--- FAIL: TestA (0.00s)\nFAIL\nFAIL\texample.com/m/a\t0.1s\nFAIL\texample.com/m/c [build failed]\n",
			want: []FailedTest{{"example.com/m/a", "TestA"}}, wantNamed: false,
		},
		{
			name: "timestamped plain go test output",
			log:  "2026-12-27T10:45:51.1769315Z --- FAIL: TestA (0.01s)\n2026-12-27T10:45:51Z FAIL\n2026-12-27T10:45:52+01:00 FAIL\texample.com/m/a\t0.02s\n",
			want: []FailedTest{{"example.com/m/a", "TestA"}}, wantNamed: true,
		},
		{
			name:      "coloured package failure line with no named test",
			log:       "\x1b[31m✖\x1b[0m  internal/p (790ms)\n",
			wantNamed: false,
		},
		{
			name: "failure resolved only by a gotestsum summary",
			log:  "--- FAIL: TestX (0.01s)\n=== FAIL: internal/p TestX (0.01s)\n",
			want: []FailedTest{{"internal/p", "TestX"}}, wantNamed: true,
		},
		{
			name: "gotestsum summary before the failure line",
			log:  "=== FAIL: internal/p TestX (0.01s)\n--- FAIL: TestX (0.01s)\n",
			want: []FailedTest{{"internal/p", "TestX"}}, wantNamed: true,
		},
		{name: "log without failures", log: "ok  \texample.com/m/a\t0.1s\n", wantNamed: false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got, named := FailingTests(c.log)
			if named != c.wantNamed {
				t.Errorf("named = %v, want %v", named, c.wantNamed)
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("tests = %v, want %v", got, c.want)
			}
		})
	}
}

func TestFailingTestsReadsGitHubActionsGotestsumLog(t *testing.T) {
	data, err := os.ReadFile("testdata/github-gotestsum.log")
	if err != nil {
		t.Fatal(err)
	}
	got, named := FailingTests(string(data))
	want := []FailedTest{{"internal/planner", "TestPlannerKillsLeftoverInNewProcessGroupAndSparesUnrelatedOne"}}
	if !named || !slices.Equal(got, want) {
		t.Errorf("FailingTests = %v, named=%v; want %v, named=true", got, named, want)
	}
}

func TestFailingTestsPackageTimeoutIsNamedByItsTests(t *testing.T) {
	data, err := os.ReadFile("testdata/github-gotestsum-timeout.log")
	if err != nil {
		t.Fatal(err)
	}
	got, named := FailingTests(string(data))
	want := []FailedTest{{"internal/cli", "TestX"}}
	if !named || !slices.Equal(got, want) {
		t.Errorf("FailingTests = %v, named=%v; want %v, named=true", got, named, want)
	}
}

func TestFailingTestsPackageFailLineNamedByTestLines(t *testing.T) {
	got, named := FailingTests("=== FAIL: internal/p  (0.00s)\n=== FAIL: internal/p TestX (0.01s)\n")
	if want := []FailedTest{{"internal/p", "TestX"}}; !named || !slices.Equal(got, want) {
		t.Errorf("FailingTests = %v, named=%v; want %v, named=true", got, named, want)
	}
}

func TestFailingTestsPackageFailLineNamedByTimeoutRunningTests(t *testing.T) {
	for _, closer := range []string{"✖  internal/cli (20m0.01s)", "FAIL\tinternal/cli\t1200.010s"} {
		log := "panic: test timed out after 20m0s\n\trunning tests:\n\t\tTestX (20m0s)\n\n" +
			"goroutine 1 [running]:\n" + closer + "\n\n=== FAIL: internal/cli  (0.00s)\n"
		got, named := FailingTests(log)
		if want := []FailedTest{{"internal/cli", "TestX"}}; !named || !slices.Equal(got, want) {
			t.Errorf("closer %q: FailingTests = %v, named=%v; want %v, named=true", closer, got, named, want)
		}
	}
}

func TestFailingTestsPackageFailWithoutNamedTestIsNotNamed(t *testing.T) {
	log := "=== FAIL: internal/a TestA (0.01s)\n=== FAIL: internal/b  (0.00s)\n"
	got, named := FailingTests(log)
	if want := []FailedTest{{"internal/a", "TestA"}}; named || !slices.Equal(got, want) {
		t.Errorf("FailingTests = %v, named=%v; want %v, named=false", got, named, want)
	}
}
