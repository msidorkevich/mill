package runner

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/price"
)

// Codex runs `codex exec` headless with JSON event output.
type Codex struct {
	Bin  string    // executable; "codex" by default
	Host host.Host // where the process runs
	// Poll is how often the output file is read while the agent runs.
	Poll time.Duration
	// Prices holds token prices keyed by model id, used to estimate the cost of runs: codex
	// reports tokens but no cost.
	Prices map[string]price.Rates
	// Sandbox is codex's --sandbox mode for roles that may edit or run commands (the
	// implementer, fixers); "workspace-write" when empty. Roles whose tools include none of
	// Edit, Write or Bash (the verifier, the planner) always run with read-only.
	Sandbox string
	// AddDirs are extra writable directories, passed as --add-dir.
	AddDirs []string
}

// NewCodex returns a codex runner using bin and h.
func NewCodex(bin string, h host.Host) *Codex {
	return &Codex{Bin: bin, Host: h, Poll: 100 * time.Millisecond}
}

// Name implements Runner.
func (c *Codex) Name() string { return "codex" }

func (c *Codex) poll() time.Duration {
	if c.Poll <= 0 {
		return 100 * time.Millisecond
	}
	return c.Poll
}

func (c *Codex) argv0() string {
	if c.Bin == "" {
		return "codex"
	}
	return c.Bin
}

// sandbox returns the --sandbox mode for a role with these tools: read-only when the role
// may neither edit nor run commands, else the configured mode.
func (c *Codex) sandbox(tools []string) string {
	if readOnlyTools(tools) {
		return "read-only"
	}
	if c.Sandbox == "" {
		return "workspace-write"
	}
	return c.Sandbox
}

// Run implements Runner.
func (c *Codex) Run(ctx context.Context, req Request) (Result, error) {
	if req.LogDir == "" {
		return Result{}, errors.New("codex runner: request has no LogDir")
	}
	if req.TmpDir == "" {
		return Result{}, errors.New("codex runner: request has no TmpDir")
	}
	if req.Model == "" {
		return Result{}, fmt.Errorf("codex runner: request has no model; set runner.codex.models.%s", req.Role)
	}
	if err := os.MkdirAll(req.LogDir, 0o755); err != nil {
		return Result{}, err
	}
	base := filepath.Join(req.LogDir, string(req.Role))
	promptPath, schemaPath := base+".prompt.md", base+".schema.json"
	streamPath, stderrPath, lastPath := base+".stream.jsonl", base+".stderr.log", base+".last-message.txt"
	if err := os.WriteFile(promptPath, []byte(req.Prompt), 0o644); err != nil {
		return Result{}, err
	}
	if len(req.Schema) > 0 {
		if err := os.WriteFile(schemaPath, req.Schema, 0o644); err != nil {
			return Result{}, err
		}
	}

	// Each run gets its own TMPDIR outside the repository, as for opencode; it is removed
	// after a successful run and kept otherwise for inspection.
	tmpDir := req.TmpDir
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("codex runner: create worker TMPDIR %s: %w", tmpDir, err)
	}
	env := setEnv(req.Env, "TMPDIR", tmpDir)

	argv := []string{c.argv0(), "exec", "--json", "--ephemeral", "--sandbox", c.sandbox(req.Tools), "-C", req.Dir}
	for _, d := range c.AddDirs {
		argv = append(argv, "--add-dir", d)
	}
	argv = append(argv, "-m", req.Model)
	if len(req.Schema) > 0 {
		argv = append(argv, "--output-schema", schemaPath)
	}
	// "-" reads the prompt from stdin, so codex never waits on a TTY.
	argv = append(argv, "-o", lastPath, "-")
	h, err := c.Host.Start(ctx, host.ProcSpec{
		Name:       req.Name,
		Argv:       argv,
		Dir:        req.Dir,
		Env:        env,
		StdinPath:  promptPath,
		StdoutPath: streamPath,
		StderrPath: stderrPath,
	})
	if err != nil {
		return Result{}, fmt.Errorf("codex runner: %w", err)
	}
	if req.OnStart != nil {
		req.OnStart(Started{PID: h.PID(), Command: filepath.Base(c.argv0()), RawPath: streamPath})
	}

	s := &codexStream{}
	var mu sync.Mutex
	run := watchStream(h, streamPath, c.poll(), req, func(line []byte) (budget.Usage, budget.Usage, bool) {
		mu.Lock()
		defer mu.Unlock()
		delta, ok := s.Handle(line)
		return delta, s.Usage, ok
	})

	res := Result{Usage: s.Usage, RawPath: streamPath}
	if res.Usage != (budget.Usage{}) {
		if usd, ok := price.Estimate(req.Model, res.Usage, c.Prices); ok {
			res.Usage.CostUSD, res.CostEstimated = usd, true
			res.Warnings = append(res.Warnings, "cost estimated from tokens (codex reports none)")
		} else {
			res.Warnings = append(res.Warnings, fmt.Sprintf("cost not reported by codex and could not be estimated: no [prices] entry for model %q", req.Model))
		}
	}
	if run.tailErr != nil {
		res.Warnings = append(res.Warnings, "reading agent output: "+run.tailErr.Error())
	}

	final := s.Final
	if strings.TrimSpace(final) == "" {
		if b, err := os.ReadFile(lastPath); err == nil {
			final = string(b)
		}
	}
	ex := run.exit
	res.CPU, res.CPUKnown = ex.CPUTime()
	switch {
	case run.overMsg != "":
		res.Status, res.Error = StatusBudgetExceeded, "codex stopped: "+run.overMsg
		if run.killErr != nil {
			res.Error += fmt.Sprintf("; killing the agent failed: %v", run.killErr)
		}
	case ctx.Err() != nil:
		res.Status, res.Error = StatusCancelled, ctx.Err().Error()
	case s.LastError != "" || ex.Code != 0 || ex.Signaled || run.waitErr != nil:
		msg := s.LastError
		if msg == "" {
			msg = fmt.Sprintf("codex exited (code %d)", ex.Code)
		}
		if run.waitErr != nil {
			msg = run.waitErr.Error() + "; " + msg
		}
		if tail := readTail(stderrPath, 2000); tail != "" {
			msg += ": " + tail
		}
		res.Status, res.Error = classifyCodexError(s.LastAPIError, msg), msg
	case strings.TrimSpace(final) == "":
		msg := "codex finished without a final message"
		if tail := readTail(stderrPath, 2000); tail != "" {
			msg += ": " + tail
		}
		res.Status, res.Error = StatusError, msg
	default:
		out, err := ExtractJSON(final)
		if err == nil && len(req.Schema) > 0 {
			err = ValidateJSON(req.Schema, out)
		}
		if err != nil {
			res.Status, res.Error = StatusError, "codex answer does not match the output schema: "+err.Error()
		} else {
			res.Status, res.Output = StatusOK, out
		}
	}
	if res.Status == StatusOK {
		if err := os.RemoveAll(tmpDir); err != nil {
			res.Warnings = append(res.Warnings, fmt.Sprintf("remove worker TMPDIR %s: %v", tmpDir, err))
		}
	}
	return res, nil
}

// classifyCodexError maps a failed codex run to a status from the structured fields of its
// last error event first, then from whole-word phrases in the message (with its stderr tail):
// a rate or usage limit is StatusRateLimited, rejected credentials StatusAuth, anything else
// StatusError.
func classifyCodexError(e apiError, msg string) Status {
	if st := e.structuredStatus(false); st != "" {
		return st
	}
	switch {
	case isRateLimitText(msg):
		return StatusRateLimited
	case isAuthText(msg):
		return StatusAuth
	case isUnreachableText(msg):
		return StatusUnreachable
	}
	return StatusError
}
