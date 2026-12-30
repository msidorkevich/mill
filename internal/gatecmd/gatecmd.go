// Package gatecmd is the gate command: it runs check_cmd (and a task's checks) on one commit
// and records the result by the commit's tree. It decides nothing that follows a result.
package gatecmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/integrate"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/sysload"
)

// DefaultAwaitPoll is how often Await reads the command in production.
const DefaultAwaitPoll = 500 * time.Millisecond

// defaultPowerPoll is how often a gate held by the battery asks again.
const defaultPowerPoll = time.Second

// Input is what a gate command runs, stored as the command's input.
type Input struct {
	Commit string `json:"commit"`            // the commit gated
	TaskID string `json:"task_id,omitempty"` // "" for a repository probe
	// Dir is an existing clean worktree at Commit to run in; "" runs in a throwaway worktree
	// created at Commit and removed afterwards.
	Dir  string   `json:"dir,omitempty"`
	Cmds []string `json:"cmds"` // check_cmd first, then the task's checks
	// ChangedFiles is the list of files the gate tells its commands about; nil means none
	// (see gate.Options.ChangedFiles).
	ChangedFiles []string `json:"changed_files"`
	Fingerprint  string   `json:"fingerprint"` // store.GateFingerprint of the gate's inputs
	Label        string   `json:"label,omitempty"`
	LogDir       string   `json:"log_dir,omitempty"` // where the command logs go
	// Root is the repository Queue resolves Commit's tree in. It is not stored: RunQueued
	// works in Deps.Paths.Root.
	Root string `json:"-"`
}

// Key is the command key of a gate of tree with fingerprint: one such gate is queued or
// running at a time.
func Key(tree, fingerprint string) string {
	return "gate " + tree + " " + fingerprint
}

// Queue queues a gate command of spec at at, keyed by the tree of spec.Commit (resolved in
// spec.Root), and returns its id. When a gate of the same key is already queued or running it
// returns that command's id.
func Queue(ctx context.Context, s *store.Store, spec Input, priority int, reason string, at time.Time) (int64, error) {
	if spec.Commit == "" || spec.Fingerprint == "" {
		return 0, fmt.Errorf("queue gate of %s: the commit and the fingerprint are required; pass both", label(spec))
	}
	if spec.Root == "" {
		return 0, fmt.Errorf("queue gate of %s: no repository root; pass the repository the commit is in", label(spec))
	}
	tree, err := gitx.TreeOf(ctx, spec.Root, spec.Commit)
	if err != nil {
		return 0, fmt.Errorf("queue gate of %s: read the tree of %s: %w; check that the commit exists in %s", label(spec), strx.Short(spec.Commit), err, spec.Root)
	}
	input, err := json.Marshal(spec)
	if err != nil {
		return 0, fmt.Errorf("queue gate of %s: encode the input: %w", label(spec), err)
	}
	id, _, err := s.QueueCommand(ctx, store.QueueSpec{
		Kind: store.CommandGate, TaskID: spec.TaskID, Key: Key(tree, spec.Fingerprint),
		Input: input, Priority: priority, Reason: reason,
	}, at)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// Deps is what RunQueued needs.
type Deps struct {
	Store *store.Store
	// Config returns the current config; it is read for each gate and on every load poll, so
	// gate_max_load and the battery limits applied to it take effect at once.
	Config func() config.Config
	Paths  project.Paths
	Host   host.Host
	Now    func() time.Time // defaults to time.Now
	Log    io.Writer        // progress lines; nil means none
	// Home is the home directory of the default worktree root; "" means os.UserHomeDir.
	Home string
	// Env is the complete environment of the commands; nil means the allowed variables of
	// this process (host.DefaultEnvAllow and env_allow).
	Env []string
	// LoadProbe reads the load for gate_max_load; nil means the system's. LoadPoll is how
	// often it is read while waiting; 0 means the gate's default.
	LoadProbe sysload.Probe
	LoadPoll  time.Duration
	// GatePower, when set, gives the live battery limits of gates; while hold is true the
	// gate waits, asking again every PowerPoll (0 means a second).
	GatePower func() (maxGates int, hold bool, reason string)
	PowerPoll time.Duration
	// ReapGrace and ReapPoll time the killing of leftover processes; zero means the host's.
	ReapGrace time.Duration
	ReapPoll  time.Duration
}

func (d Deps) now() time.Time {
	if d.Now != nil {
		return d.Now()
	}
	return time.Now()
}

func (d Deps) logf(format string, a ...any) {
	if d.Log != nil {
		fmt.Fprintf(d.Log, format+"\n", a...)
	}
}

// Outcome is what RunQueued did.
type Outcome struct {
	Status    string      // store.CommandDone, CommandFailed or CommandSkipped
	Reason    string      // the command's outcome text
	Result    gate.Result // the gate result; zero when skipped
	Reused    bool        // a recorded pass of the same tree and fingerprint was reused
	ResultRef string      // the result file; "" when skipped
}

// RunQueued runs the claimed gate command cmd: it skips a task gate whose commit is no longer
// the task's head, reuses a recorded pass of the same tree and fingerprint, or runs the
// commands (with one re-run of failing ones) and records the result. It takes no gate slot:
// the caller holds it. The command is ended on every path but an error or an interruption,
// where it stays running for its holder to requeue.
func RunQueued(ctx context.Context, d Deps, cmd store.Command) (Outcome, error) {
	if cmd.Kind != store.CommandGate {
		return Outcome{}, fmt.Errorf("run gate command %d: it is a %s command, not a %s command", cmd.ID, cmd.Kind, store.CommandGate)
	}
	var in Input
	if err := json.Unmarshal(cmd.Input, &in); err != nil {
		return Outcome{}, fmt.Errorf("run gate command %d: read its input: %w; fail the command and queue the gate again", cmd.ID, err)
	}
	if in.Commit == "" || in.Fingerprint == "" {
		return Outcome{}, fmt.Errorf("run gate command %d: its input has no commit or fingerprint; fail the command and queue the gate again", cmd.ID)
	}
	root := d.Paths.Root

	// The start check: a task gate gates the task's head only.
	if in.TaskID != "" {
		br, err := d.Store.GetBranch(ctx, in.TaskID)
		if err != nil {
			return Outcome{}, fmt.Errorf("run gate command %d: read the branch of %s: %w", cmd.ID, in.TaskID, err)
		}
		head, err := gitx.RevParse(ctx, root, br.Name)
		if err != nil {
			return Outcome{}, fmt.Errorf("run gate command %d: read the head of %s (%s): %w; check that the branch exists", cmd.ID, in.TaskID, br.Name, err)
		}
		if head != in.Commit {
			reason := fmt.Sprintf("commit %s is no longer the head of %s (%s)", strx.Short(in.Commit), in.TaskID, strx.Short(head))
			if err := d.Store.SkipCommand(ctx, cmd.ID, reason, d.now()); err != nil {
				return Outcome{}, err
			}
			d.logf("gate %d: skipped: %s", cmd.ID, reason)
			return Outcome{Status: store.CommandSkipped, Reason: reason}, nil
		}
	}

	tree, err := gitx.TreeOf(ctx, root, in.Commit)
	if err != nil {
		return Outcome{}, fmt.Errorf("run gate command %d: read the tree of %s: %w; check that the commit exists", cmd.ID, strx.Short(in.Commit), err)
	}
	ref := filepath.Join(d.Paths.Runs, "gates", fmt.Sprintf("%d.json", cmd.ID))

	// Reuse a recorded pass of the same tree and inputs.
	if prev, ok, err := d.Store.PassedGate(ctx, tree, in.Fingerprint); err != nil {
		return Outcome{}, fmt.Errorf("run gate command %d: %w", cmd.ID, err)
	} else if ok {
		var g gate.Result
		if err := json.Unmarshal(prev.Result, &g); err != nil {
			return Outcome{}, fmt.Errorf("run gate command %d: read the recorded pass of tree %s: %w", cmd.ID, strx.Short(tree), err)
		}
		g.Passed = true
		if err := writeResult(ref, g); err != nil {
			return Outcome{}, fmt.Errorf("run gate command %d: %w", cmd.ID, err)
		}
		reason := fmt.Sprintf("passed: reused the pass of tree %s", strx.Short(tree))
		if prev.TaskID != "" {
			reason += " recorded by " + prev.TaskID
		}
		if err := d.Store.FinishCommand(ctx, cmd.ID, store.CommandDone, reason, ref, d.now()); err != nil {
			return Outcome{}, err
		}
		d.logf("gate %d: %s", cmd.ID, reason)
		return Outcome{Status: store.CommandDone, Reason: reason, Result: g, Reused: true, ResultRef: ref}, nil
	}

	cfg := d.Config()
	if err := waitPower(ctx, d, cmd.ID); err != nil {
		return Outcome{}, fmt.Errorf("run gate command %d: %w", cmd.ID, err)
	}
	g, err := run(ctx, d, cfg, cmd.ID, in)
	if err != nil {
		return Outcome{}, err
	}

	if err := writeResult(ref, g); err != nil {
		return Outcome{}, fmt.Errorf("run gate command %d: %w", cmd.ID, err)
	}
	status, reason := store.CommandFailed, "red: "+failReason(g)
	if g.Passed {
		status, reason = store.CommandDone, "passed"
		if g.Reason != "" {
			reason = "passed: " + g.Reason
		}
		// Only a pass outright is reused: a flaky pass or one with skipped commands is not.
		if g.Reason == "" && !slices.ContainsFunc(g.Commands, func(c gate.CmdResult) bool { return c.Skipped }) {
			res, err := json.Marshal(g)
			if err != nil {
				return Outcome{}, fmt.Errorf("run gate command %d: encode the result: %w", cmd.ID, err)
			}
			if err := d.Store.RecordGatePass(ctx, tree, in.Fingerprint, in.TaskID, res); err != nil {
				return Outcome{}, fmt.Errorf("run gate command %d: %w", cmd.ID, err)
			}
		}
	}
	if err := d.Store.FinishCommand(ctx, cmd.ID, status, reason, ref, d.now()); err != nil {
		return Outcome{}, err
	}
	d.logf("gate %d: %s", cmd.ID, reason)
	return Outcome{Status: status, Reason: reason, Result: g, ResultRef: ref}, nil
}

// run runs in's commands in in.Dir or in a throwaway worktree at in.Commit, which it removes.
// A failure that passes on its re-run counts as a pass, with Reason naming the re-run. A gate
// that cannot run is a failure with Reason saying why.
func run(ctx context.Context, d Deps, cfg config.Config, id int64, in Input) (g gate.Result, err error) {
	dir := in.Dir
	if dir == "" {
		home := d.Home
		if home == "" {
			if home, err = os.UserHomeDir(); err != nil {
				return g, fmt.Errorf("run gate command %d: no home directory for the default worktree root; set worktree_root: %w", id, err)
			}
		}
		parent := filepath.Join(cfg.Worktrees(d.Paths.Root, home), ".gate")
		wt, err := integrate.Add(ctx, d.Paths.Root, parent, fmt.Sprintf("gate-%d-", id), in.Commit, nil)
		if err != nil {
			return g, fmt.Errorf("run gate command %d: %w", id, err)
		}
		defer func() {
			if rerr := wt.Remove(ctx); rerr != nil {
				err = errors.Join(err, fmt.Errorf("run gate command %d: %w", id, rerr))
			}
		}()
		dir = wt.Dir()
	}
	logDir := in.LogDir
	if logDir == "" {
		logDir = filepath.Join(d.Paths.Runs, "gates", fmt.Sprintf("%d", id))
	}
	env := d.Env
	if env == nil {
		env = host.AllowEnv(os.Environ(), append(append([]string{}, host.DefaultEnvAllow...), cfg.EnvAllow...))
	}
	lbl := in.Label
	if lbl == "" {
		lbl = label(in) + " gate"
	}
	probe := d.LoadProbe
	if probe == nil {
		probe = sysload.System()
	}
	load := &gate.LoadWait{Probe: probe, Poll: d.LoadPoll, Now: d.Now,
		Logf: func(format string, a ...any) { d.logf("gate %d: "+format, append([]any{id}, a...)...) }}
	load.Probe = &liveLoadProbe{Probe: probe, lw: load, cfg: d.Config}
	load.Probe.(*liveLoadProbe).refresh()
	load.OnWait = func(l float64) {
		d.logf("gate %d: waiting for load (%.2f > gate_max_load %g)", id, l, load.Max)
	}
	req := gate.Request{
		Options: gate.Options{
			Host: d.Host, Fallback: host.NewExec(), Dir: dir, Cmds: in.Cmds, ChangedFiles: in.ChangedFiles, LogDir: logDir,
			Env: env, ExtraEnv: cfg.GateEnv, SpareProcesses: cfg.SpareProcessRegexps(), Timeout: cfg.GateTimeout.Duration,
			Nice: cfg.GateNice, Label: lbl, TestReports: cfg.TestReports, Probe: probe,
			ReapGrace: d.ReapGrace, ReapPoll: d.ReapPoll,
		},
		Now:  d.Now,
		Load: load,
	}
	out, err := integrate.Run(ctx, req, true, cfg.Rerun)
	if err != nil {
		return g, fmt.Errorf("run gate command %d: %w", id, err)
	}
	if err := ctx.Err(); err != nil {
		return g, fmt.Errorf("gate command %d interrupted: %w", id, err)
	}
	g = out.Result
	if err := integrate.CannotRun(g); err != nil {
		g.Passed = false
		g.Reason = "the gate could not run: " + err.Error()
		return g, nil
	}
	if !g.Passed && out.Rerun.Passed {
		g.Passed = true
		g.Reason = "the failing commands passed on a re-run: " + strings.Join(out.Rerun.Commands, ", ")
	}
	return g, nil
}

// waitPower returns once d.GatePower holds no gate, or with ctx's error when ctx ends first.
func waitPower(ctx context.Context, d Deps, id int64) error {
	if d.GatePower == nil {
		return nil
	}
	poll := d.PowerPoll
	if poll <= 0 {
		poll = defaultPowerPoll
	}
	waited := false
	for {
		_, hold, reason := d.GatePower()
		if !hold {
			return ctx.Err()
		}
		if !waited {
			waited = true
			d.logf("gate %d: waiting: %s", id, reason)
		}
		t := time.NewTimer(poll)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}

// liveLoadProbe re-reads gate_max_load and the load wait into its load wait before every
// reading, so a config change applies to the next poll. A limit of 0 (or no wait) reads as an
// idle machine, which ends a wait in progress.
type liveLoadProbe struct {
	sysload.Probe
	lw  *gate.LoadWait
	cfg func() config.Config
}

func (p *liveLoadProbe) refresh() {
	cfg := p.cfg()
	p.lw.Max = cfg.MaxLoad(p.Probe.CPUs())
	p.lw.Wait = cfg.GateLoadWait.Duration
	if p.lw.Wait <= 0 {
		p.lw.Max = 0
	}
}

func (p *liveLoadProbe) Load1() (float64, error) {
	p.refresh()
	if p.lw.Max <= 0 {
		return 0, nil
	}
	return p.Probe.Load1()
}

// failReason names the failing commands of g, or why it could not run.
func failReason(g gate.Result) string {
	var failed []string
	for _, c := range g.Commands {
		if !c.Passed() && !c.Skipped {
			failed = append(failed, c.Cmd)
		}
	}
	if len(failed) == 0 || strings.HasPrefix(g.Reason, "the gate could not run") {
		if g.Reason != "" {
			return g.Reason
		}
		return "no command passed"
	}
	return strings.Join(failed, ", ") + " failed"
}

// writeResult writes g as JSON to path, creating its directory.
func writeResult(path string, g gate.Result) error {
	b, err := json.MarshalIndent(g, "", "  ")
	if err != nil {
		return fmt.Errorf("encode the gate result: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create %s: %w; check that the runs directory is writable", filepath.Dir(path), err)
	}
	if err := os.WriteFile(path, append(b, '\n'), 0o644); err != nil {
		return fmt.Errorf("write the gate result %s: %w; check that the runs directory is writable", path, err)
	}
	return nil
}

// label names what in gates: its task, or "the repository".
func label(in Input) string {
	if in.TaskID != "" {
		return in.TaskID
	}
	return "the repository"
}

// ended reports whether status is that of an ended command.
func ended(status string) bool {
	return status == store.CommandDone || status == store.CommandFailed || status == store.CommandSkipped
}

// Result reads the result of the ended gate command id: the gate result from its result file
// (zero when it was skipped), its status and its reason. A command still queued or running is
// an error.
func Result(ctx context.Context, s *store.Store, id int64) (gate.Result, string, string, error) {
	c, err := s.CommandByID(ctx, id)
	if err != nil {
		return gate.Result{}, "", "", err
	}
	if !ended(c.State) {
		return gate.Result{}, c.State, "", fmt.Errorf("read the result of gate command %d: it is %s, not ended; wait for it with Await", id, c.State)
	}
	if c.State == store.CommandSkipped {
		return gate.Result{}, c.State, c.Outcome, nil
	}
	if c.ResultRef == "" {
		return gate.Result{}, c.State, c.Outcome, fmt.Errorf("read the result of gate command %d: it ended %s with no result file; queue the gate again", id, c.State)
	}
	b, err := os.ReadFile(c.ResultRef)
	if err != nil {
		return gate.Result{}, c.State, c.Outcome, fmt.Errorf("read the result of gate command %d: %w; queue the gate again", id, err)
	}
	var g gate.Result
	if err := json.Unmarshal(b, &g); err != nil {
		return gate.Result{}, c.State, c.Outcome, fmt.Errorf("read the result of gate command %d: %s is not a gate result: %w; queue the gate again", id, c.ResultRef, err)
	}
	return g, c.State, c.Outcome, nil
}

// Await waits until the command id ends and returns it, reading it every poll. It fails when
// ctx is done, or at once when end is closed while the command has not ended: whatever would
// have run it is gone. A nil end never closes.
func Await(ctx context.Context, s *store.Store, id int64, poll time.Duration, end <-chan struct{}) (store.Command, error) {
	if poll <= 0 {
		poll = DefaultAwaitPoll
	}
	t := time.NewTicker(poll)
	defer t.Stop()
	for {
		c, err := s.CommandByID(ctx, id)
		if err != nil {
			return store.Command{}, err
		}
		if ended(c.State) {
			return c, nil
		}
		select {
		case <-t.C:
		case <-end:
			// Read once more: the command may have ended just before its runner did.
			c, err := s.CommandByID(ctx, id)
			if err != nil {
				return store.Command{}, err
			}
			if ended(c.State) {
				return c, nil
			}
			return store.Command{}, fmt.Errorf("await gate command %d: what runs it ended while it is %s; queue the gate again", id, c.State)
		case <-ctx.Done():
			return store.Command{}, fmt.Errorf("await gate command %d: %w", id, ctx.Err())
		}
	}
}
