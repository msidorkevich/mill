package runner

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/price"
	"github.com/msidorkevich/mill/internal/testenv"
)

const opencodeTestModel = "opencode/glm-5.3"

// fakeOpencode is a fake opencode executable and the files it records.
type fakeOpencode struct {
	bin, argsFile, envFile, stdinFile string
}

// args returns the argv the fake was called with, without argv[0].
func (f fakeOpencode) args(t *testing.T) []string {
	t.Helper()
	b, err := os.ReadFile(f.argsFile)
	if err != nil {
		t.Fatalf("fake opencode was not run: %v", err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00")
}

// env returns the value of key in the fake's environment.
func (f fakeOpencode) env(t *testing.T, key string) string {
	t.Helper()
	b, err := os.ReadFile(f.envFile)
	if err != nil {
		t.Fatalf("fake opencode was not run: %v", err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(l, key+"="); ok {
			return v
		}
	}
	return ""
}

// writeFakeOpencode writes an executable that answers --version with 2.4.1; otherwise it
// records its argv, environment and stdin, replays
// fixture (a file under testdata/opencode, or "" for none), prints lines, then runs tail.
func writeFakeOpencode(t *testing.T, fixture string, lines []string, tail string) fakeOpencode {
	t.Helper()
	dir := t.TempDir()
	f := fakeOpencode{bin: filepath.Join(dir, "opencode"), argsFile: filepath.Join(dir, "args"),
		envFile: filepath.Join(dir, "env"), stdinFile: filepath.Join(dir, "stdin")}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString(`if [ "$1" = --version ]; then echo 2.4.1; exit 0; fi` + "\n")
	b.WriteString(`printf '%s\0' "$@" > ` + testenv.Quote(f.argsFile) + "\n")
	b.WriteString("env > " + testenv.Quote(f.envFile) + "\n")
	b.WriteString("cat > " + testenv.Quote(f.stdinFile) + "\n")
	if fixture != "" {
		abs, err := filepath.Abs(filepath.Join("testdata", "opencode", fixture))
		if err != nil {
			t.Fatal(err)
		}
		b.WriteString("cat " + testenv.Quote(abs) + "\n")
	}
	for _, l := range lines {
		b.WriteString("printf '%s\\n' " + testenv.Quote(l) + "\n")
	}
	b.WriteString(tail + "\n")
	testenv.WriteExecutable(t, f.bin, []byte(b.String()))
	return f
}

func newTestOpencode(bin string) *Opencode {
	o := NewOpencode(bin, host.NewExec())
	o.Poll = 5 * time.Millisecond
	return o
}

func opencodeReq(t *testing.T) Request {
	req := baseReq(t)
	req.Model = opencodeTestModel
	req.Tools = []string{"Read", "Edit", "Bash"}
	return req
}

func runOpencode(t *testing.T, o *Opencode, req Request) Result {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	res, err := o.Run(ctx, req)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

const summarySchema = `{"type":"object","required":["summary","files_changed"],"properties":{"summary":{"type":"string"},"files_changed":{"type":"array","items":{"type":"string"}}},"additionalProperties":false}`

func TestOpencodeArgvIsRunWithModelAndPromptWithSchemaOnStdin(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "v2.4.1-edit.jsonl", nil, "")
	req := opencodeReq(t)
	req.Schema = json.RawMessage(summarySchema)
	res := runOpencode(t, newTestOpencode(f.bin), req)
	if res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	want := []string{"run", "--standalone", "--archived", "--format", "json", "--model", opencodeTestModel}
	if args := f.args(t); !slices.Equal(args, want) {
		t.Fatalf("argv = %q, want %q", args, want)
	}
	b, err := os.ReadFile(f.stdinFile)
	if err != nil {
		t.Fatal(err)
	}
	prompt := string(b)
	if !strings.HasPrefix(prompt, "do the thing") || !strings.Contains(prompt, summarySchema) ||
		!strings.Contains(prompt, "only one JSON object") {
		t.Fatalf("prompt on stdin does not carry the schema and the answer instruction:\n%s", prompt)
	}
	if b, _ := os.ReadFile(filepath.Join(req.LogDir, "implementer.prompt.md")); string(b) != prompt {
		t.Fatalf("prompt file = %q, want the prompt sent", b)
	}
	if raw, _ := os.ReadFile(res.RawPath); !strings.Contains(string(raw), `"type":"step_finish"`) {
		t.Fatal("raw stream not kept in LogDir")
	}
}

func TestOpencodePromptLargerThanArgLimitReachesAgentWhole(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "v2.4.1-verify.jsonl", nil, "")
	req := opencodeReq(t)
	// Over 1 MiB, with no repeating period that a truncation could hide behind.
	var big strings.Builder
	for i := 0; big.Len() <= 1<<20+1024; i++ {
		fmt.Fprintf(&big, "line %d of the verifier prompt\n", i)
	}
	req.Prompt = big.String()
	runOpencode(t, newTestOpencode(f.bin), req)
	got, err := os.ReadFile(f.stdinFile)
	if err != nil {
		t.Fatalf("fake opencode was not run: %v", err)
	}
	if string(got) != req.Prompt {
		t.Fatalf("fake received %d bytes on stdin, want the %d-byte prompt byte for byte", len(got), len(req.Prompt))
	}
	for _, a := range f.args(t) {
		if len(a) > 1024 || strings.Contains(a, "line 0 of the verifier prompt") {
			t.Fatalf("argv carries the prompt (%d-byte argument)", len(a))
		}
	}
}

func TestOpencodeReportsStepUsageLiveAndSumsIt(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "v2.4.1-edit.jsonl", nil, "")
	req := opencodeReq(t)
	var mu sync.Mutex
	var deltas []budget.Usage
	req.OnUsage = func(d budget.Usage) { mu.Lock(); deltas = append(deltas, d); mu.Unlock() }
	res := runOpencode(t, newTestOpencode(f.bin), req)
	want := budget.Usage{InputTokens: 6656, OutputTokens: 152, CacheReadTokens: 22136,
		CostUSD: 0.00108441 + 0.00033631 + 0.00031776}
	if res.Status != StatusOK || !sameUsage(res.Usage, want) || res.CostEstimated {
		t.Fatalf("result = %+v, want ok with usage %+v", res, want)
	}
	if len(deltas) != 3 {
		t.Fatalf("got %d OnUsage deltas, want one per step_finish (3): %+v", len(deltas), deltas)
	}
	var sum budget.Usage
	for _, d := range deltas {
		sum = sum.Add(d)
	}
	if !sameUsage(sum, want) {
		t.Fatalf("sum of OnUsage deltas = %+v, want %+v", sum, want)
	}
}

func TestOpencodeExtractsTheAnswer(t *testing.T) {
	t.Parallel()
	t.Run("recorded", func(t *testing.T) {
		f := writeFakeOpencode(t, "v2.4.1-edit.jsonl", nil, "")
		req := opencodeReq(t)
		req.Schema = json.RawMessage(summarySchema)
		res := runOpencode(t, newTestOpencode(f.bin), req)
		var out struct {
			FilesChanged []string `json:"files_changed"`
		}
		if res.Status != StatusOK || json.Unmarshal(res.Output, &out) != nil || len(out.FilesChanged) != 1 || out.FilesChanged[0] != "a.txt" {
			t.Fatalf("result = %+v, output %s", res, res.Output)
		}
		if _, err := os.Stat(req.TmpDir); !os.IsNotExist(err) {
			t.Fatalf("TMPDIR %s not removed after a successful run: %v", req.TmpDir, err)
		}
	})
	t.Run("fenced", func(t *testing.T) {
		text := "Done.\n\n```json\n{\"summary\":\"ok\",\"files_changed\":[]}\n```\n"
		line, _ := json.Marshal(map[string]any{"type": "text", "part": map[string]any{"type": "text", "text": text}})
		f := writeFakeOpencode(t, "", []string{string(line), stepFinish(`,"cost":0.01`)}, "")
		req := opencodeReq(t)
		req.Schema = json.RawMessage(summarySchema)
		res := runOpencode(t, newTestOpencode(f.bin), req)
		if res.Status != StatusOK || string(res.Output) != `{"summary":"ok","files_changed":[]}` {
			t.Fatalf("result = %+v, output %s", res, res.Output)
		}
	})
}

func TestOpencodeAnswerFailingTheSchemaIsAnError(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "v2.4.1-verify.jsonl", nil, "")
	req := opencodeReq(t)
	req.Schema = json.RawMessage(summarySchema)
	res := runOpencode(t, newTestOpencode(f.bin), req)
	if res.Status != StatusError || len(res.Output) != 0 {
		t.Fatalf("result = %+v, want an error", res)
	}
	if !strings.Contains(res.Error, "summary") && !strings.Contains(res.Error, "files_changed") {
		t.Fatalf("error does not name the validation failure: %q", res.Error)
	}
	if !strings.Contains(res.Error, "verdict") && !strings.Contains(res.Error, "files_changed") {
		t.Fatalf("error does not name the offending field: %q", res.Error)
	}
}

func TestOpencodeAnswerWithoutJSONIsAnError(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "", []string{`{"type":"text","part":{"type":"text","text":"all done"}}`, stepFinish(`,"cost":0.01`)}, "")
	res := runOpencode(t, newTestOpencode(f.bin), opencodeReq(t))
	if res.Status != StatusError || !strings.Contains(res.Error, "no JSON object") {
		t.Fatalf("result = %+v, want an error naming the missing JSON", res)
	}
}

func TestOpencodeDeniedShellCallIsAWarning(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "v2.4.1-denied.jsonl", nil, "")
	res := runOpencode(t, newTestOpencode(f.bin), opencodeReq(t))
	if res.Status != StatusOK {
		t.Fatalf("result = %+v, want ok despite the denied call", res)
	}
	found := false
	for _, w := range res.Warnings {
		if strings.Contains(w, "denied: shell") && strings.Contains(w, "rm a.txt") {
			found = true
		}
	}
	if !found {
		t.Fatalf("warnings = %q, want the denied shell call", res.Warnings)
	}
}

func stepFinish(extra string) string {
	return `{"type":"step_finish","part":{"type":"step-finish","reason":"tool-calls","tokens":{"input":1000,"output":200,"reasoning":0,"cache":{"read":0,"write":0}}` + extra + `}}`
}

func TestOpencodeBudgetLimitKillsTheProcess(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	afterKill := filepath.Join(dir, "survived")
	// Two steps cross the 2000-token limit; the fake then blocks until it is killed. It sleeps
	// past the test's deadline, so a run that never kills it fails as "did not stop".
	f := writeFakeOpencode(t, "", []string{stepFinish(`,"cost":0.01`), stepFinish(`,"cost":0.01`)},
		"sleep 90\ntouch "+testenv.Quote(afterKill))
	req := opencodeReq(t)
	req.Budget = budget.Limits{Tokens: 2000}
	req.Count = budget.CountBillable
	var mu sync.Mutex
	var reported budget.Usage
	req.OnUsage = func(d budget.Usage) { mu.Lock(); reported = reported.Add(d); mu.Unlock() }

	o := newTestOpencode(f.bin)
	// The deadline is generous for a loaded machine (process start-up dominates); the
	// context outlives it so only the budget kill can end the run before the deadline.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	type outcome struct {
		res Result
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		res, err := o.Run(ctx, req)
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
	want := budget.Usage{InputTokens: 2000, OutputTokens: 400, CostUSD: 0.02}
	mu.Lock()
	defer mu.Unlock()
	if !sameUsage(res.Usage, want) || !sameUsage(reported, want) {
		t.Fatalf("usage = %+v, reported %+v, want %+v", res.Usage, reported, want)
	}
	if _, err := os.Stat(afterKill); !os.IsNotExist(err) {
		t.Fatalf("the fake kept running after the kill: %v", err)
	}
}

func TestOpencodeErrorMapping(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name   string
		lines  []string
		tail   string
		status Status
		want   string
	}{
		{"non-zero exit", nil, "echo 'boom: model not found' >&2; exit 3", StatusError, "boom: model not found"},
		{"rate limit", []string{`{"type":"error","error":{"name":"APIError","data":{"message":"429 Too Many Requests"}}}`}, "exit 1", StatusRateLimited, "429"},
		{"insufficient balance", []string{`{"type":"error","error":{"name":"APIError","data":{"message":"Insufficient balance"}}}`}, "", StatusError, "add credits"},
		{"auth", []string{`{"type":"error","error":{"name":"ProviderAuthError","data":{"message":"401 Unauthorized"}}}`}, "exit 1", StatusAuth, "Unauthorized"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			f := writeFakeOpencode(t, "", c.lines, c.tail)
			res := runOpencode(t, newTestOpencode(f.bin), opencodeReq(t))
			if res.Status != c.status || !strings.Contains(res.Error, c.want) {
				t.Fatalf("result = %+v, want %s with %q", res, c.status, c.want)
			}
		})
	}
}

func TestOpencodeCancelledContext(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "", []string{stepFinish(`,"cost":0.01`)}, "sleep 30")
	req := opencodeReq(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req.OnUsage = func(budget.Usage) { cancel() }
	res, err := newTestOpencode(f.bin).Run(ctx, req)
	if err != nil || res.Status != StatusCancelled {
		t.Fatalf("result = %+v, %v; want cancelled", res, err)
	}
}

func TestOpencodeConfigAndTmpdirAreSetOutsideTheWorktree(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "v2.4.1-edit.jsonl", nil, "")
	req := opencodeReq(t)
	req.ProtectedPaths = []string{"/repo/.mill"}
	res := runOpencode(t, newTestOpencode(f.bin), req)
	if res.Status != StatusOK {
		t.Fatalf("result = %+v", res)
	}
	cfg := f.env(t, "OPENCODE_CONFIG")
	if cfg != filepath.Join(req.LogDir, "opencode.json") {
		t.Fatalf("OPENCODE_CONFIG = %q, want opencode.json in LogDir %s", cfg, req.LogDir)
	}
	if inside, err := pathWithin(cfg, req.Dir); err != nil || inside {
		t.Fatalf("config %s lies inside the worktree %s (%v)", cfg, req.Dir, err)
	}
	b, err := os.ReadFile(cfg)
	if err != nil || !strings.Contains(string(b), "/repo/.mill") {
		t.Fatalf("config = %s, %v; want the protected path denied", b, err)
	}
	var oc struct {
		Permission struct {
			External map[string]string `json:"external_directory"`
		} `json:"permission"`
	}
	if err := json.Unmarshal(b, &oc); err != nil {
		t.Fatalf("config is not valid JSON: %v\n%s", err, b)
	}
	if ext := oc.Permission.External; ext["*"] != "deny" || ext[req.TmpDir] != "allow" || ext[req.TmpDir+"/**"] != "allow" {
		t.Fatalf("external_directory = %v, want deny except the attempt TMPDIR %s", ext, req.TmpDir)
	}
	if got := f.env(t, "TMPDIR"); got != req.TmpDir {
		t.Fatalf("TMPDIR = %q, want %q", got, req.TmpDir)
	}
	entries, err := os.ReadDir(req.Dir)
	if err != nil || len(entries) != 0 {
		t.Fatalf("worktree holds %v (%v), want nothing written there", entries, err)
	}
}

func TestOpencodeEstimatesMissingCostFromPrices(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "", []string{stepFinish(""), `{"type":"text","part":{"type":"text","text":"{\"ok\":true}"}}`, stepFinish("")}, "")
	o := newTestOpencode(f.bin)
	o.Prices = map[string]price.Rates{opencodeTestModel: {Input: 1, Output: 5}}
	res := runOpencode(t, o, opencodeReq(t))
	// 2000 input at $1/M plus 400 output at $5/M.
	want := 2000*1.0/1e6 + 400*5.0/1e6
	if res.Status != StatusOK || !res.CostEstimated || math.Abs(res.Usage.CostUSD-want) > 1e-12 {
		t.Fatalf("result = %+v, want cost %v estimated", res, want)
	}
}

func TestOpencodeUnpricedModelIsNotEstimated(t *testing.T) {
	t.Parallel()
	f := writeFakeOpencode(t, "", []string{stepFinish(""), `{"type":"text","part":{"type":"text","text":"{\"ok\":true}"}}`}, "")
	res := runOpencode(t, newTestOpencode(f.bin), opencodeReq(t))
	if res.Status != StatusOK || res.CostEstimated || res.Usage.CostUSD != 0 {
		t.Fatalf("result = %+v, want no estimate", res)
	}
	if !strings.Contains(strings.Join(res.Warnings, "\n"), "could not be estimated") {
		t.Fatalf("warnings = %q, want a note that the cost is unknown", res.Warnings)
	}
}

func TestOpencodeName(t *testing.T) {
	if n := NewOpencode("opencode", host.NewExec()).Name(); n != "opencode" {
		t.Fatalf("Name() = %q", n)
	}
}
