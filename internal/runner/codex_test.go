package runner

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/testenv"
)

const (
	codexTestModel  = "gpt-5.6-luna"
	codexTestSchema = `{"type":"object","required":["verdict","summary"],"properties":{"verdict":{"type":"string"},"summary":{"type":"string"}}}`
)

// codexFake is a fake codex executable and the files it records.
type codexFake struct {
	bin, argsFile, stdinFile string
}

// args returns the argv the fake was called with, without argv[0].
func (f codexFake) args(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(f.argsFile)
	if err != nil {
		t.Fatalf("fake codex was not run: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}

// codexFakeSpec says what the fake codex does after recording its argv and stdin.
type codexFakeSpec struct {
	fixture string   // file under testdata/codex to print, or "" for none
	lines   []string // extra stdout lines after the fixture
	last    string   // written to the -o file when non-empty
	tail    string   // shell run last, e.g. "exit 3"
}

// codexWriteFake writes a fake codex that records its argv and stdin, prints the fixture and
// lines, writes the -o file and runs tail.
func codexWriteFake(t *testing.T, spec codexFakeSpec) codexFake {
	t.Helper()
	dir := t.TempDir()
	f := codexFake{bin: filepath.Join(dir, "codex"), argsFile: filepath.Join(dir, "args"), stdinFile: filepath.Join(dir, "stdin")}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString(`printf '%s\0' "$@" > ` + testenv.Quote(f.argsFile) + "\n")
	b.WriteString("cat > " + testenv.Quote(f.stdinFile) + "\n")
	b.WriteString("out=\nprev=\nfor a in \"$@\"; do if [ \"$prev\" = -o ]; then out=$a; fi; prev=$a; done\n")
	if spec.fixture != "" {
		abs, err := filepath.Abs(filepath.Join("testdata", "codex", spec.fixture))
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString("cat " + testenv.Quote(abs) + "\n")
	}
	for _, l := range spec.lines {
		b.WriteString("printf '%s\\n' " + testenv.Quote(l) + "\n")
	}
	if spec.last != "" {
		b.WriteString(`if [ -n "$out" ]; then printf '%s' ` + testenv.Quote(spec.last) + ` > "$out"; fi` + "\n")
	}
	b.WriteString(spec.tail + "\n")
	testenv.WriteExecutable(t, f.bin, []byte(b.String()))
	return f
}

func codexNew(bin string) *Codex {
	c := NewCodex(bin, host.NewExec())
	c.Poll = 5 * time.Millisecond
	return c
}

func codexReq(t *testing.T) Request {
	req := baseReq(t)
	req.Model = codexTestModel
	req.Schema = json.RawMessage(codexTestSchema)
	return req
}

func codexRun(t *testing.T, c *Codex, req Request) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := c.Run(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func codexTurnCompleted(input, cached, output int) string {
	b, _ := json.Marshal(map[string]any{"type": "turn.completed", "usage": map[string]int{
		"input_tokens": input, "cached_input_tokens": cached, "output_tokens": output}})
	return string(b)
}

func TestCodexArgvAndPromptOnStdin(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{fixture: codexFixture})
	c := codexNew(f.bin)
	c.Sandbox = "danger-full-access"
	c.AddDirs = []string{"/extra/one", "/extra/two"}
	req := codexReq(t)
	var started Started
	req.OnStart = func(s Started) { started = s }
	res := codexRun(t, c, req)
	if res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	base := filepath.Join(req.LogDir, string(req.Role))
	want := []string{"exec", "--json", "--ephemeral", "--sandbox", "danger-full-access", "-C", req.Dir,
		"--add-dir", "/extra/one", "--add-dir", "/extra/two", "-m", codexTestModel,
		"--output-schema", base + ".schema.json", "-o", base + ".last-message.txt", "-"}
	if got := f.args(t); strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("argv = %q\nwant   %q", got, want)
	}
	schema, err := os.ReadFile(base + ".schema.json")
	if err != nil || string(schema) != codexTestSchema {
		t.Fatalf("schema file = %q, %v", schema, err)
	}
	stdin, err := os.ReadFile(f.stdinFile)
	if err != nil || string(stdin) != req.Prompt {
		t.Fatalf("stdin = %q, %v; want the prompt %q", stdin, err, req.Prompt)
	}
	if started.Command != "codex" || started.RawPath != base+".stream.jsonl" || res.RawPath != started.RawPath {
		t.Fatalf("started = %+v, raw path %q", started, res.RawPath)
	}
	if _, err := os.Stat(req.TmpDir); !os.IsNotExist(err) {
		t.Fatalf("TMPDIR %s kept after a successful run: %v", req.TmpDir, err)
	}
}

func TestCodexDefaultSandboxAndNoSchema(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{fixture: codexFixture})
	req := codexReq(t)
	req.Schema = nil
	res := codexRun(t, codexNew(f.bin), req)
	if res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	args := strings.Join(f.args(t), " ")
	if !strings.Contains(args, "--sandbox workspace-write ") || strings.Contains(args, "--output-schema") || strings.Contains(args, "--add-dir") {
		t.Fatalf("argv = %s", args)
	}
}

// codexSandboxArg returns the value following --sandbox in the argv the fake recorded.
func codexSandboxArg(t *testing.T, f codexFake) string {
	t.Helper()
	args := f.args(t)
	for i, a := range args {
		if a == "--sandbox" && i+1 < len(args) {
			return args[i+1]
		}
	}
	t.Fatalf("argv has no --sandbox: %q", args)
	return ""
}

func TestCodexReadOnlyRolesRunWithReadOnlySandbox(t *testing.T) {
	t.Parallel()
	for _, role := range []Role{RoleVerifier, RolePlanner} {
		f := codexWriteFake(t, codexFakeSpec{fixture: codexFixture})
		c := codexNew(f.bin)
		c.Sandbox = "danger-full-access"
		req := codexReq(t)
		req.Role = role
		req.Tools = []string{"Read", "Glob", "Grep"}
		if res := codexRun(t, c, req); res.Status != StatusOK {
			t.Fatalf("%s: result = %+v", role, res)
		}
		if got := codexSandboxArg(t, f); got != "read-only" {
			t.Errorf("%s: --sandbox %q, want read-only", role, got)
		}
	}
}

func TestCodexImplementerKeepsConfiguredSandbox(t *testing.T) {
	t.Parallel()
	for configured, want := range map[string]string{"danger-full-access": "danger-full-access", "": "workspace-write"} {
		f := codexWriteFake(t, codexFakeSpec{fixture: codexFixture})
		c := codexNew(f.bin)
		c.Sandbox = configured
		req := codexReq(t)
		req.Role = RoleImplementer
		req.Tools = []string{"Bash", "Read", "Edit", "Write", "Glob", "Grep"}
		if res := codexRun(t, c, req); res.Status != StatusOK {
			t.Fatalf("sandbox %q: result = %+v", configured, res)
		}
		if got := codexSandboxArg(t, f); got != want {
			t.Errorf("configured sandbox %q: --sandbox %q, want %q", configured, got, want)
		}
	}
}

func TestCodexFixtureReturnsVerdictAndUsage(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{fixture: codexFixture})
	req := codexReq(t)
	var mu sync.Mutex
	var reported budget.Usage
	req.OnUsage = func(d budget.Usage) { mu.Lock(); reported = reported.Add(d); mu.Unlock() }
	res := codexRun(t, codexNew(f.bin), req)
	if res.Status != StatusOK || string(res.Output) != codexVerdict {
		t.Fatalf("result = %+v, output %s", res, res.Output)
	}
	want := budget.Usage{InputTokens: 28114 - 13824, CacheReadTokens: 13824, OutputTokens: 116}
	mu.Lock()
	defer mu.Unlock()
	if res.Usage != want || reported != want {
		t.Fatalf("usage = %+v, reported %+v, want %+v", res.Usage, reported, want)
	}
	if res.CostEstimated || len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "cost not reported by codex") {
		t.Fatalf("warnings = %q, estimated %v", res.Warnings, res.CostEstimated)
	}
}

func TestCodexCostEstimatedWithPrice(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{fixture: codexFixture})
	c := codexNew(f.bin)
	c.Prices = map[string]price.Rates{codexTestModel: {Input: 1, Output: 10, CacheRead: 0.1}}
	res := codexRun(t, c, codexReq(t))
	if res.Status != StatusOK || !res.CostEstimated {
		t.Fatalf("result = %+v", res)
	}
	want := (float64(28114-13824)*1 + 116*10 + 13824*0.1) / 1e6
	if diff := res.Usage.CostUSD - want; diff > 1e-12 || diff < -1e-12 {
		t.Fatalf("cost = %v, want %v", res.Usage.CostUSD, want)
	}
	if len(res.Warnings) != 1 || !strings.Contains(res.Warnings[0], "estimated from tokens") {
		t.Fatalf("warnings = %q", res.Warnings)
	}
}

func TestCodexCostNotReportedWithoutPrice(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{fixture: codexFixture})
	res := codexRun(t, codexNew(f.bin), codexReq(t))
	if res.Usage.CostUSD != 0 || res.CostEstimated {
		t.Fatalf("result = %+v", res)
	}
	want := `cost not reported by codex and could not be estimated: no [prices] entry for model "gpt-5.6-luna"`
	if len(res.Warnings) != 1 || res.Warnings[0] != want {
		t.Fatalf("warnings = %q, want %q", res.Warnings, want)
	}
}

func TestCodexFinalFallsBackToLastMessageFile(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{lines: []string{codexTurnCompleted(100, 0, 10)}, last: codexVerdict})
	res := codexRun(t, codexNew(f.bin), codexReq(t))
	if res.Status != StatusOK || string(res.Output) != codexVerdict {
		t.Fatalf("result = %+v", res)
	}
}

func TestCodexAnswerNotMatchingSchemaIsError(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{lines: []string{
		`{"type":"item.completed","item":{"id":"i","type":"agent_message","text":"{\"verdict\":\"pass\"}"}}`}})
	res := codexRun(t, codexNew(f.bin), codexReq(t))
	if res.Status != StatusError || !strings.Contains(res.Error, "does not match the output schema") {
		t.Fatalf("result = %+v", res)
	}
}

func TestCodexErrorMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		spec   codexFakeSpec
		status Status
		want   []string
	}{
		{"non-zero exit", codexFakeSpec{tail: "echo 'boom: model not found' >&2; exit 3"}, StatusError,
			[]string{"codex exited (code 3)", "boom: model not found"}},
		{"turn failed", codexFakeSpec{
			lines: []string{`{"type":"turn.failed","error":{"message":"stream disconnected"}}`},
			tail:  "echo 'codex stderr detail' >&2; exit 1"}, StatusError,
			[]string{"stream disconnected", "codex stderr detail"}},
		{"error event with zero exit", codexFakeSpec{
			lines: []string{`{"type":"error","message":"model overloaded"}`},
			tail:  "echo 'stderr tail' >&2"}, StatusError,
			[]string{"model overloaded", "stderr tail"}},
		{"usage limit", codexFakeSpec{
			lines: []string{`{"type":"error","message":"You've hit your usage limit. Try again later."}`},
			tail:  "exit 1"}, StatusRateLimited, []string{"usage limit"}},
		{"rate limit on stderr", codexFakeSpec{tail: "echo 'HTTP 429 Too Many Requests' >&2; exit 1"},
			StatusRateLimited, []string{"429"}},
		{"missing final message", codexFakeSpec{
			lines: []string{codexTurnCompleted(100, 0, 10)},
			tail:  "echo 'no answer produced' >&2"}, StatusError,
			[]string{"codex finished without a final message", "no answer produced"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := codexWriteFake(t, c.spec)
			req := codexReq(t)
			res := codexRun(t, codexNew(f.bin), req)
			if res.Status != c.status {
				t.Fatalf("result = %+v, want %s", res, c.status)
			}
			for _, w := range c.want {
				if !strings.Contains(res.Error, w) {
					t.Fatalf("error = %q, want it to contain %q", res.Error, w)
				}
			}
			if _, err := os.Stat(req.TmpDir); err != nil {
				t.Fatalf("TMPDIR removed after a failed run: %v", err)
			}
		})
	}
}

func TestCodexBudgetLimitKillsTheProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	afterKill := filepath.Join(dir, "survived")
	// Two turns cross the 2000-token limit; the fake then blocks until it is killed. It sleeps
	// past the test's deadline, so a run that never kills it fails as "did not stop".
	f := codexWriteFake(t, codexFakeSpec{
		lines: []string{codexTurnCompleted(1000, 0, 200), codexTurnCompleted(1000, 0, 200)},
		tail:  "sleep 90\ntouch " + testenv.Quote(afterKill),
	})
	req := codexReq(t)
	req.Budget = budget.Limits{Tokens: 2000}
	req.Count = budget.CountBillable
	var mu sync.Mutex
	var reported budget.Usage
	req.OnUsage = func(d budget.Usage) { mu.Lock(); reported = reported.Add(d); mu.Unlock() }

	c := codexNew(f.bin)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := c.Run(ctx, req)
		done <- outcome{res, err}
	}()
	deadline := time.Now().Add(60 * time.Second)
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	var out outcome
wait:
	for {
		select {
		case out = <-done:
			break wait
		case <-tick.C:
			if time.Now().After(deadline) {
				t.Fatal("run did not stop when the budget was exceeded")
			}
		}
	}
	if out.err != nil {
		t.Fatal(out.err)
	}
	res := out.res
	if res.Status != StatusBudgetExceeded || !strings.Contains(res.Error, "token limit") {
		t.Fatalf("result = %+v, want budget_exceeded", res)
	}
	want := budget.Usage{InputTokens: 2000, OutputTokens: 400}
	mu.Lock()
	defer mu.Unlock()
	if res.Usage != want || reported != want {
		t.Fatalf("usage = %+v, reported %+v, want %+v", res.Usage, reported, want)
	}
	if _, err := os.Stat(afterKill); !os.IsNotExist(err) {
		t.Fatalf("the fake kept running after the kill: %v", err)
	}
}

func TestCodexCancelledContext(t *testing.T) {
	t.Parallel()
	f := codexWriteFake(t, codexFakeSpec{lines: []string{codexTurnCompleted(100, 0, 10)}, tail: "sleep 30"})
	req := codexReq(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req.OnUsage = func(budget.Usage) { cancel() }
	res, err := codexNew(f.bin).Run(ctx, req)
	if err != nil || res.Status != StatusCancelled {
		t.Fatalf("result = %+v, %v; want cancelled", res, err)
	}
}

func TestCodexMissingModelNamesTheConfigKey(t *testing.T) {
	t.Parallel()
	req := codexReq(t)
	req.Model = ""
	_, err := codexNew("codex").Run(context.Background(), req)
	if err == nil || !strings.Contains(err.Error(), "runner.codex.models.implementer") {
		t.Fatalf("err = %v", err)
	}
}

func TestCodexAuthHint(t *testing.T) {
	t.Parallel()
	if got := AuthHint("codex"); got != "run `codex login`" {
		t.Fatalf("AuthHint(codex) = %q", got)
	}
}
