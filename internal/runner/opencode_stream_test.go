package runner

import (
	"bufio"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/runner/testdata"
)

// replayOpencode feeds a recorded fixture through the parser line by line and returns the
// parser and the usage deltas it reported.
func replayOpencode(t *testing.T, name string) (*opencodeStream, []budget.Usage) {
	t.Helper()
	f, err := testdata.FS.Open("opencode/" + name)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	s := &opencodeStream{}
	var deltas []budget.Usage
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if u, ok := s.Handle(sc.Bytes()); ok {
			deltas = append(deltas, u)
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	return s, deltas
}

func sameUsage(a, b budget.Usage) bool {
	return a.InputTokens == b.InputTokens && a.OutputTokens == b.OutputTokens &&
		a.CacheReadTokens == b.CacheReadTokens && a.CacheWriteTokens == b.CacheWriteTokens &&
		math.Abs(a.CostUSD-b.CostUSD) < 1e-12
}

func TestOpencodeStreamSumsStepUsageWithReasoningAsOutput(t *testing.T) {
	cases := []struct {
		file  string
		steps int
		want  budget.Usage
	}{
		// 6455+121+80 input; (12+36)+(28+40)+(36+0) output; 3072+9472+9592 cache read.
		{"v2.4.1-edit.jsonl", 3, budget.Usage{InputTokens: 6656, OutputTokens: 152,
			CacheReadTokens: 22136, CostUSD: 0.00108441 + 0.00033631 + 0.00031776}},
		// 7084+247 input; (13+167)+(46+103) output; 2432+9472 cache read.
		{"v2.4.1-denied.jsonl", 2, budget.Usage{InputTokens: 7331, OutputTokens: 329,
			CacheReadTokens: 11904, CostUSD: 0.00122556 + 0.00039571}},
		// 10566+138 input; (49+41)+(40+43) output; 0+10565 cache read.
		{"v2.4.1-verify.jsonl", 2, budget.Usage{InputTokens: 10704, OutputTokens: 173,
			CacheReadTokens: 10565, CostUSD: 0.022032 + 0.003219}},
	}
	for _, c := range cases {
		s, deltas := replayOpencode(t, c.file)
		if len(deltas) != c.steps {
			t.Errorf("%s: %d step deltas, want %d", c.file, len(deltas), c.steps)
		}
		var sum budget.Usage
		for _, d := range deltas {
			sum = sum.Add(d)
		}
		if !sameUsage(sum, c.want) {
			t.Errorf("%s: summed deltas %+v, want %+v", c.file, sum, c.want)
		}
		if !sameUsage(s.Usage, c.want) {
			t.Errorf("%s: usage %+v, want %+v", c.file, s.Usage, c.want)
		}
		if !s.CostReported {
			t.Errorf("%s: cost not reported", c.file)
		}
	}
}

func TestOpencodeStreamFirstStepDelta(t *testing.T) {
	_, deltas := replayOpencode(t, "v2.4.1-denied.jsonl")
	want := budget.Usage{InputTokens: 7084, OutputTokens: 180, CacheReadTokens: 2432, CostUSD: 0.00122556}
	if len(deltas) == 0 || !sameUsage(deltas[0], want) {
		t.Fatalf("deltas %+v, first want %+v", deltas, want)
	}
}

func TestOpencodeStreamFinalTextIsLastTextPart(t *testing.T) {
	cases := map[string]string{
		"v2.4.1-edit.jsonl":   `{"summary": "Read a.txt (contained 'hello') and appended the line 'world' to it using the edit tool", "files_changed": ["a.txt"]}`,
		"v2.4.1-denied.jsonl": `{"summary": "The command ` + "`rm a.txt`" + ` could not be run: the shell tool call was rejected by the permission system (Permission denied: shell), so no file was deleted.", "files_changed": []}`,
		"v2.4.1-verify.jsonl": `{"verdict":"pass","summary":"a.txt contains exactly the required lines \"hello\" and \"world\".","findings":[]}`,
	}
	for file, want := range cases {
		s, _ := replayOpencode(t, file)
		if s.Final != want {
			t.Errorf("%s: final %q, want %q", file, s.Final, want)
		}
	}
}

func TestOpencodeStreamDeniedShellCallWarnsWithoutError(t *testing.T) {
	s, _ := replayOpencode(t, "v2.4.1-denied.jsonl")
	if len(s.Warnings) != 1 || s.Warnings[0] != "denied: shell: rm a.txt" {
		t.Errorf("warnings %q, want [denied: shell: rm a.txt]", s.Warnings)
	}
	if s.LastError != "" {
		t.Errorf("error %q, want none", s.LastError)
	}
	for _, f := range []string{"v2.4.1-edit.jsonl", "v2.4.1-verify.jsonl"} {
		s, _ := replayOpencode(t, f)
		if len(s.Warnings) != 0 || s.LastError != "" {
			t.Errorf("%s: warnings %q error %q, want none", f, s.Warnings, s.LastError)
		}
	}
}

func TestOpencodeStreamReplaysBothVersions(t *testing.T) {
	// Usage is the sum of each fixture's step_finish parts: output is output+reasoning, and
	// tokens.total (1.19.5 only) is counted nowhere.
	cases := []struct {
		file     string
		usage    budget.Usage
		final    string
		warnings []string
	}{
		{
			file: "v2.4.1-edit.jsonl",
			usage: budget.Usage{InputTokens: 6656, OutputTokens: 152, CacheReadTokens: 22136,
				CostUSD: 0.00108441 + 0.00033631 + 0.00031776},
			final: `{"summary": "Read a.txt (contained 'hello') and appended the line 'world' to it using the edit tool", "files_changed": ["a.txt"]}`,
		},
		{
			file: "v2.4.1-denied.jsonl",
			usage: budget.Usage{InputTokens: 7331, OutputTokens: 329, CacheReadTokens: 11904,
				CostUSD: 0.00122556 + 0.00039571},
			final:    `{"summary": "The command ` + "`rm a.txt`" + ` could not be run: the shell tool call was rejected by the permission system (Permission denied: shell), so no file was deleted.", "files_changed": []}`,
			warnings: []string{"denied: shell: rm a.txt"},
		},
		{
			file: "v2.4.1-verify.jsonl",
			usage: budget.Usage{InputTokens: 10704, OutputTokens: 173, CacheReadTokens: 10565,
				CostUSD: 0.022032 + 0.003219},
			final: `{"verdict":"pass","summary":"a.txt contains exactly the required lines \"hello\" and \"world\".","findings":[]}`,
		},
		{
			file: "v1.19.5-edit.jsonl",
			usage: budget.Usage{InputTokens: 11028, OutputTokens: 331, CacheReadTokens: 21760,
				CostUSD: 0.00618296 + 0.001567728 + 0.001270592},
			final: `{"summary": "Read a.txt and appended the line \"world\" after the existing \"hello\" line.", "files_changed": ["a.txt"]}`,
		},
		{
			file: "v1.19.5-denied.jsonl",
			usage: budget.Usage{InputTokens: 329, OutputTokens: 208, CacheReadTokens: 21248,
				CostUSD: 0.00128992 + 0.001470192},
			final:    `{"summary": "The ` + "`rm a.txt`" + ` command was blocked by a permission rule that denies bash commands (only ` + "`cat` and `ls`" + ` are allowed), so no deletion occurred.", "files_changed": []}`,
			warnings: []string{"denied: bash: rm a.txt"},
		},
	}
	for _, c := range cases {
		t.Run(c.file, func(t *testing.T) {
			s, _ := replayOpencode(t, c.file)
			if !sameUsage(s.Usage, c.usage) {
				t.Errorf("usage %+v, want %+v", s.Usage, c.usage)
			}
			if !s.CostReported {
				t.Error("cost not reported")
			}
			if s.Final != c.final {
				t.Errorf("final %q, want %q", s.Final, c.final)
			}
			if out, err := ExtractJSON(s.Final); err != nil || len(out) == 0 {
				t.Errorf("final answer JSON %q, error %v", out, err)
			}
			if !slices.Equal(s.Warnings, c.warnings) {
				t.Errorf("warnings %q, want %q", s.Warnings, c.warnings)
			}
			if s.LastError != "" {
				t.Errorf("error %q, want none", s.LastError)
			}
		})
	}
}

func TestOpencodeStreamFailedShellCallThatIsNotADenialIsIgnored(t *testing.T) {
	for _, tool := range []string{"bash", "shell"} {
		s := &opencodeStream{}
		s.Handle([]byte(`{"type":"tool_use","part":{"tool":"` + tool + `","state":{"status":"error","input":{"command":"false"},"error":"command exited with code 1"}}}`))
		if len(s.Warnings) != 0 || s.LastError != "" {
			t.Errorf("%s: warnings %q error %q, want none", tool, s.Warnings, s.LastError)
		}
	}
}

func TestOpencodeStreamKeepsLastErrorMessage(t *testing.T) {
	s := &opencodeStream{}
	s.Handle([]byte(`{"type":"error","error":"first failure"}`))
	s.Handle([]byte(`{"type":"error","error":{"name":"APIError","data":{"message":"Rate limit exceeded (429)"}}}`))
	s.Handle([]byte(`{"type":"step_fin`)) // partial line is skipped
	if s.LastError != "APIError: Rate limit exceeded (429)" {
		t.Errorf("last error %q", s.LastError)
	}
	if st, _ := classifyOpencodeError(s.LastAPIError, s.LastError); st != StatusRateLimited {
		t.Errorf("status %s, want %s", st, StatusRateLimited)
	}
}

func TestOpencodeStreamWithoutCostReportsNoCost(t *testing.T) {
	s := &opencodeStream{}
	u, ok := s.Handle([]byte(`{"type":"step_finish","part":{"tokens":{"input":5,"output":1,"reasoning":2,"cache":{"read":3,"write":4}}}}`))
	if !ok || !sameUsage(u, budget.Usage{InputTokens: 5, OutputTokens: 3, CacheReadTokens: 3, CacheWriteTokens: 4}) {
		t.Errorf("delta %+v ok %v", u, ok)
	}
	if s.CostReported {
		t.Error("cost reported for a step without cost")
	}
}

func TestClassifyOpencodeError(t *testing.T) {
	cases := []struct {
		msg      string
		api      apiError
		status   Status
		contains string
	}{
		{"APIError: Rate limit exceeded, retry later", apiError{}, StatusRateLimited, ""},
		{"provider returned HTTP 429 Too Many Requests", apiError{}, StatusRateLimited, ""},
		{"Insufficient balance on your account", apiError{}, StatusError, "add credits to the provider"},
		{"insufficient credits", apiError{}, StatusError, "add credits to the provider"},
		{"insufficient_quota: you exceeded your quota", apiError{}, StatusError, "add credits to the provider"},
		{"HTTP 401 Unauthorized", apiError{}, StatusAuth, ""},
		{"Invalid API key provided", apiError{}, StatusAuth, ""},
		{"ProviderAuthError: no credentials for opencode", apiError{Code: "ProviderAuthError"}, StatusAuth, ""},
		{"model returned malformed output", apiError{}, StatusError, "model returned malformed output"},
	}
	for _, c := range cases {
		st, msg := classifyOpencodeError(c.api, c.msg)
		if st != c.status {
			t.Errorf("%q: status %s, want %s", c.msg, st, c.status)
		}
		if !strings.Contains(msg, c.msg) || (c.contains != "" && !strings.Contains(msg, c.contains)) {
			t.Errorf("%q: message %q, want it to keep the text and contain %q", c.msg, msg, c.contains)
		}
	}
}

func TestLastOpencodeTextReturnsLastTextTruncatedFromEnd(t *testing.T) {
	path := testdata.Copy(t, "opencode/v2.4.1-verify.jsonl")
	want := `{"verdict":"pass","summary":"a.txt contains exactly the required lines \"hello\" and \"world\".","findings":[]}`
	if got := LastOpencodeText(path, 10000); got != want {
		t.Errorf("full text %q, want %q", got, want)
	}
	if got := LastOpencodeText(path, 15); got != want[len(want)-15:] {
		t.Errorf("truncated text %q, want %q", got, want[len(want)-15:])
	}
	if got := LastOpencodeText(filepath.Join(t.TempDir(), "missing.jsonl"), 100); got != "" {
		t.Errorf("missing file text %q, want empty", got)
	}
}

func TestLastOpencodeTextJoinsTextsOfLastStep(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s.jsonl")
	lines := []string{
		`{"type":"step_start","part":{}}`,
		`{"type":"text","part":{"text":"old"}}`,
		`{"type":"step_start","part":{}}`,
		`{"type":"text","part":{"text":"one"}}`,
		`{"type":"text","part":{"text":"two"}}`,
		`{"type":"step_start","part":{}}`,
		`{"type":"tool_use","part":{"tool":"read","state":{"status":"completed"}}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := LastOpencodeText(path, 100); got != "one\ntwo" {
		t.Errorf("text %q, want %q", got, "one\ntwo")
	}
}
