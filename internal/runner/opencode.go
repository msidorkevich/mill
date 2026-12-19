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

// Opencode runs `opencode run` headless with JSON event output.
type Opencode struct {
	Bin  string    // executable; "opencode" by default
	Host host.Host // where the process runs
	// Poll is how often the output file is read while the agent runs.
	Poll time.Duration
	// Prices holds token prices keyed by full model id (e.g. "opencode/glm-5.3"), used to
	// estimate the cost of runs whose steps reported none.
	Prices map[string]price.Rates
	// DataDir, when set, holds opencode's XDG data, config, state and cache directories.
	DataDir string
}

// NewOpencode returns an opencode runner using bin and h.
func NewOpencode(bin string, h host.Host) *Opencode {
	return &Opencode{Bin: bin, Host: h, Poll: 100 * time.Millisecond}
}

// Name implements Runner.
func (o *Opencode) Name() string { return "opencode" }

func (o *Opencode) poll() time.Duration {
	if o.Poll <= 0 {
		return 100 * time.Millisecond
	}
	return o.Poll
}

func (o *Opencode) argv0() string {
	if o.Bin == "" {
		return "opencode"
	}
	return o.Bin
}

// opencodePrompt appends the output schema to prompt: opencode has no schema flag, so the
// agent is asked to answer with the JSON object alone.
func opencodePrompt(prompt string, schema []byte) string {
	if len(schema) == 0 {
		return prompt
	}
	return prompt + "\n\nWhen you are done, answer with only one JSON object matching this JSON Schema, and nothing else:\n\n```json\n" +
		string(schema) + "\n```\n"
}

// Run implements Runner.
func (o *Opencode) Run(ctx context.Context, req Request) (Result, error) {
	if req.LogDir == "" {
		return Result{}, errors.New("opencode runner: request has no LogDir")
	}
	if req.TmpDir == "" {
		return Result{}, errors.New("opencode runner: request has no TmpDir")
	}
	if req.Model == "" {
		return Result{}, errors.New("opencode runner: request has no model; set the role's model to a provider/model id such as opencode/glm-5.3")
	}
	xdg, err := OpencodeDataEnv(o.DataDir)
	if err != nil {
		return Result{Status: StatusError, Error: err.Error()}, nil
	}
	baseEnv := req.Env
	if len(xdg) > 0 && baseEnv == nil {
		// A nil Env means "inherit"; keep that when adding to it.
		baseEnv = os.Environ()
	}
	for _, kv := range xdg {
		k, v, _ := strings.Cut(kv, "=")
		baseEnv = setEnv(baseEnv, k, v)
	}
	series, err := o.version(ctx, baseEnv)
	if err != nil {
		return Result{Status: StatusError, Error: err.Error()}, nil
	}
	if err := os.MkdirAll(req.LogDir, 0o755); err != nil {
		return Result{}, err
	}
	base := filepath.Join(req.LogDir, string(req.Role))
	promptPath, streamPath, stderrPath := base+".prompt.md", base+".stream.jsonl", base+".stderr.log"

	prompt := opencodePrompt(req.Prompt, req.Schema)
	if err := os.WriteFile(promptPath, []byte(prompt), 0o644); err != nil {
		return Result{}, err
	}
	configPath, err := WriteOpencodeConfig(req.LogDir, req.Dir, req.TmpDir, req.Tools, req.ProtectedPaths)
	if err != nil {
		return Result{}, fmt.Errorf("opencode runner: %w", err)
	}

	// Each run gets its own TMPDIR outside the repository, as for claude; it is removed after
	// a successful run and kept otherwise for inspection.
	tmpDir := req.TmpDir
	if err := os.MkdirAll(tmpDir, 0o755); err != nil {
		return Result{}, fmt.Errorf("opencode runner: create worker TMPDIR %s: %w", tmpDir, err)
	}
	env := setEnv(baseEnv, "TMPDIR", tmpDir)
	env = setEnv(env, "OPENCODE_CONFIG", configPath)

	// --standalone and --archived exist only in opencode 2.4. The prompt goes on stdin, not
	// argv: `opencode run` appends piped stdin to its message, and a large verifier prompt
	// would exceed the argument limit.
	argv := []string{o.argv0(), "run"}
	if series == "2.4" {
		argv = append(argv, "--standalone", "--archived")
	}
	argv = append(argv, "--format", "json", "--model", req.Model)
	h, err := o.Host.Start(ctx, host.ProcSpec{
		Name:       req.Name,
		Argv:       argv,
		Dir:        req.Dir,
		Env:        env,
		StdinPath:  promptPath,
		StdoutPath: streamPath,
		StderrPath: stderrPath,
	})
	if err != nil {
		return Result{}, fmt.Errorf("opencode runner: %w", err)
	}
	if req.OnStart != nil {
		req.OnStart(Started{PID: h.PID(), Command: filepath.Base(o.argv0()), RawPath: streamPath})
	}

	s := &opencodeStream{}
	var mu sync.Mutex
	run := watchStream(h, streamPath, o.poll(), req, func(line []byte) (budget.Usage, budget.Usage, bool) {
		mu.Lock()
		defer mu.Unlock()
		delta, ok := s.Handle(line)
		return delta, s.Usage, ok
	})
	ex, waitErr, overMsg, killErr, tailErr := run.exit, run.waitErr, run.overMsg, run.killErr, run.tailErr

	res := Result{Usage: s.Usage, RawPath: streamPath}
	res.CPU, res.CPUKnown = ex.CPUTime()
	res.Warnings = append(res.Warnings, s.Warnings...)
	if !s.CostReported && res.Usage != (budget.Usage{}) {
		if usd, ok := price.Estimate(req.Model, res.Usage, o.Prices); ok {
			res.Usage.CostUSD, res.CostEstimated = usd, true
			res.Warnings = append(res.Warnings, "cost estimated from tokens (opencode reported none)")
		} else {
			res.Warnings = append(res.Warnings, fmt.Sprintf("cost could not be estimated: no [prices] entry for model %q", req.Model))
		}
	}
	if tailErr != nil {
		res.Warnings = append(res.Warnings, "reading agent output: "+tailErr.Error())
	}

	switch {
	case overMsg != "":
		res.Status, res.Error = StatusBudgetExceeded, "opencode stopped: "+overMsg
		if killErr != nil {
			res.Error += fmt.Sprintf("; killing the agent failed: %v", killErr)
		}
	case ctx.Err() != nil:
		res.Status, res.Error = StatusCancelled, ctx.Err().Error()
	case s.LastError != "" || ex.Code != 0 || ex.Signaled || waitErr != nil:
		msg := s.LastError
		if msg == "" {
			msg = fmt.Sprintf("opencode exited (code %d)", ex.Code)
		}
		if waitErr != nil {
			msg = waitErr.Error() + "; " + msg
		}
		if tail := readTail(stderrPath, 2000); tail != "" {
			msg += ": " + tail
		}
		res.Status, res.Error = classifyOpencodeError(s.LastAPIError, msg)
	default:
		out, err := ExtractJSON(s.Final)
		if err == nil && len(req.Schema) > 0 {
			err = ValidateJSON(req.Schema, out)
		}
		if err != nil {
			res.Status, res.Error = StatusError, "opencode answer does not match the output schema: "+err.Error()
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

// streamRun is how a watched agent process ended.
type streamRun struct {
	exit    host.Exit
	waitErr error
	overMsg string // why the budget stopped the agent; "" when it did not
	killErr error  // killing the agent after the budget was exceeded failed
	tailErr error  // reading the stream file failed
}

// watchStream tails streamPath every poll while h runs, feeding each line to handle, which
// returns the line's usage delta, the usage spent so far and whether the line carried usage.
// Deltas go to req.OnUsage; once req.Budget is exceeded the process is killed. handle is
// called from one goroutine at a time.
func watchStream(h host.Handle, streamPath string, poll time.Duration, req Request,
	handle func(line []byte) (delta, spent budget.Usage, ok bool)) streamRun {
	var (
		mu       sync.Mutex
		run      streamRun
		wg       sync.WaitGroup
		done     = make(chan struct{})
		stopping bool
	)
	onLine := func(line []byte) {
		delta, spent, ok := handle(line)
		if !ok {
			return
		}
		if req.OnUsage != nil && delta != (budget.Usage{}) {
			req.OnUsage(delta)
		}
		if over, why := budget.Exceeded(spent, req.Budget, req.Count); over {
			mu.Lock()
			first := !stopping
			stopping = true
			if first {
				run.overMsg = why
			}
			mu.Unlock()
			if first {
				if err := h.Kill(); err != nil {
					mu.Lock()
					run.killErr = err
					mu.Unlock()
				}
			}
		}
	}
	var tailErr error
	wg.Add(1)
	go func() {
		defer wg.Done()
		tailErr = tailFile(streamPath, poll, done, onLine)
	}()
	ex, waitErr := h.Wait()
	close(done)
	wg.Wait()
	mu.Lock()
	defer mu.Unlock()
	run.exit, run.waitErr, run.tailErr = ex, waitErr, tailErr
	return run
}
