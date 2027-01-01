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
	// Triage, when set, triages a failure of the commands inside this gate command, so its
	// re-runs and its run on the starting point hold the command's gate slot (see gate.Triage):
	// the command's result is then the triaged gate. Without it the failing commands are
	// re-run and triaged too (see RunQueued), but never run on a starting point.
	Triage *TriageInput `json:"triage,omitempty"`
	// NarrowFirst is how many of the last Cmds (a task's checks) run first (see
	// gate.Options.NarrowFirst).
	NarrowFirst int `json:"narrow_first,omitempty"`
	// NoRecordPass records no pass for reuse: the task that queued the gate records it once
	// its worktree is found clean after the gate.
	NoRecordPass bool `json:"no_record_pass,omitempty"`
	// NoLoadWait starts the commands without waiting for the load to drop: the task that
	// queued the gate already waited for it.
	NoLoadWait bool `json:"no_load_wait,omitempty"`
	// Awaited says that the caller that queued the gate waits for it and acts on its result
	// (publish.GateAtHead), as a task's attempt does (see AwaitedByAttempt).
	Awaited bool `json:"awaited,omitempty"`
	// Branches are the task ids a combined check probe merges (see CombinedProbe).
	Branches []string `json:"branches,omitempty"`
	// Root is the repository Queue resolves Commit's tree in. It is not stored: RunQueued
	// works in Deps.Paths.Root.
	Root string `json:"-"`
}

// TriageInput is the triage of a task's gate command: the re-runs follow gate_rerun and rerun,
// and with gate_check_base the commands that still fail run on Base too.
type TriageInput struct {
	Base string `json:"base"` // the task's starting point
}

// Key is the command key of a gate of tree with fingerprint: one such gate is queued or
// running at a time.
func Key(tree, fingerprint string) string {
	return "gate " + tree + " " + fingerprint
}

// Queue queues a gate command of spec at at, keyed by the tree of spec.Commit (resolved in
// spec.Root), and returns its id. When a gate of the same key is already queued or running it
// returns that command's id. A triaged gate (spec.Triage) is keyed by its task and starting
// point too: it joins only the same task's triaged gate, never a probe's or another caller's
// gate of the same tree, whose result carries no triage and whose options are not the task's.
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
	key := Key(tree, spec.Fingerprint)
	if spec.Triage != nil {
		key += " triage " + spec.TaskID + " " + spec.Triage.Base
	}
	id, _, err := s.QueueCommand(ctx, store.QueueSpec{
		Kind: store.CommandGate, TaskID: spec.TaskID, Key: key,
		Input: input, Priority: priority, Reason: reason,
	}, at)
	if err != nil {
		return 0, err
	}
	return id, nil
}

// CombinedLabel is the label of a repository gate that is a combined check probe: one gate that
// merges the checks of several task branches (Input.Branches).
const CombinedLabel = "combined check"

// AwaitedByAttempt reports whether c is the gate command of a task's attempt: one a pipeline
// queued with its triage (Input.Triage) and waits for itself, acting on its result. So is the
// gate of a head that the one who queued it waits for (Input.Awaited). A gate command whose input cannot be read counts as not awaited by an attempt.
func AwaitedByAttempt(c store.Command) bool {
	var in Input
	if c.Kind != store.CommandGate || json.Unmarshal(c.Input, &in) != nil {
		return false
	}
	return in.Triage != nil || in.Awaited
}

// CombinedProbe reports whether c is a combined check probe: a repository gate command (no task)
// labelled CombinedLabel. branches are the task ids it merges, nil for the base alone or for a
// probe queued before Input.Branches existed. A command whose input cannot be read is not a probe.
func CombinedProbe(c store.Command) (branches []string, ok bool) {
	var in Input
	if c.Kind != store.CommandGate || c.TaskID != "" || json.Unmarshal(c.Input, &in) != nil || in.Label != CombinedLabel {
		return nil, false
	}
	return in.Branches, true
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
// commands (with a re-run of failing ones) and records the result. It takes no gate slot:
// the caller holds it. Without Input.Triage the command passes when its failing commands all
// pass on one re-run (rerunResult), and the result file also holds the triage of its re-runs
// (ResultTriaged), for a caller that treats a flaky gate differently, whoever queued the
// command. The command is ended on every path but an error or an interruption,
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

	ref := filepath.Join(d.Paths.Runs, "gates", fmt.Sprintf("%d.json", cmd.ID))
	h := Hooks{Prefix: fmt.Sprintf("gate %d", cmd.ID), LogID: cmd.ID}
	// The store's error is the gate's error, also when the command was requeued or taken over.
	h.OnRerun = func(ctx context.Context, step string) error {
		return d.Store.SetCommandStep(ctx, cmd.ID, cmd.Holder, step, d.now())
	}
	var left triageLeftovers
	h.Leftovers = &left
	if in.Triage != nil {
		h.Triage = triage(d, in, cmd.ID)
	} else {
		h.Triage = &gate.Triage{Rerun: true, Narrow: d.Config().Rerun}
	}
	out, err := RunSpec(ctx, d, in, h)
	if err != nil {
		return Outcome{}, fmt.Errorf("run gate command %d: %w", cmd.ID, err)
	}
	g := out.Result
	if in.Triage == nil && !out.Reused {
		g = rerunResult(out)
	}
	if err := writeResult(ref, g, out.Ran, out.Triage, left); err != nil {
		return Outcome{}, fmt.Errorf("run gate command %d: %w", cmd.ID, err)
	}
	status, reason := store.CommandFailed, "red: "+failReason(g)
	if out.Reused {
		status, reason = store.CommandDone, out.Reason
	} else if g.Passed {
		status, reason = store.CommandDone, "passed"
		if g.Reason != "" {
			reason = "passed: " + g.Reason
		}
	}
	if err := d.Store.FinishCommand(ctx, cmd.ID, status, reason, ref, d.now()); err != nil {
		return Outcome{}, err
	}
	d.logf("gate %d: %s", cmd.ID, reason)
	return Outcome{Status: status, Reason: reason, Result: g, Reused: out.Reused, ResultRef: ref}, nil
}

// rerunResult is the result of a gate command without Input.Triage: the first run of its
// commands, passed when every failing one passed on its one re-run, with Reason naming them. A
// third run, which only tells flaky tests from real failures, does not make it pass. A gate
// that could not run is a failure with Reason saying why.
func rerunResult(out SpecOutcome) gate.Result {
	g := out.Ran
	if err := integrate.CannotRun(g); err != nil {
		g.Passed = false
		g.Reason = "the gate could not run: " + err.Error()
		return g
	}
	if g.Passed || out.Triage == nil || !out.Triage.Gate.Passed || len(out.Triage.ThirdRun) > 0 {
		return g
	}
	var failed []string
	for _, c := range g.Commands {
		if !c.Passed() {
			failed = append(failed, c.Cmd)
		}
	}
	g.Passed = true
	g.Reason = passedOnRerun(failed)
	return g
}

// run runs in's commands in in.Dir or in a throwaway worktree at in.Commit, which it removes.
// A failure that passes on its re-run counts as a pass, with Reason naming the re-run. A gate
// that cannot run is a failure with Reason saying why. Errors of the hooks are returned as
// they are.
func run(ctx context.Context, d Deps, cfg config.Config, in Input, h Hooks) (out ran, err error) {
	dir := in.Dir
	if dir == "" {
		home := d.Home
		if home == "" {
			if home, err = os.UserHomeDir(); err != nil {
				return out, fmt.Errorf("no home directory for the default worktree root; set worktree_root: %w", err)
			}
		}
		parent := filepath.Join(cfg.Worktrees(d.Paths.Root, home), ".gate")
		wt, err := integrate.Add(ctx, d.Paths.Root, parent, fmt.Sprintf("gate-%d-", h.LogID), in.Commit, nil)
		if err != nil {
			return out, err
		}
		defer func() {
			if rerr := wt.Remove(ctx); rerr != nil {
				err = errors.Join(err, rerr)
			}
		}()
		dir = wt.Dir()
	}
	logDir := in.LogDir
	if logDir == "" {
		if h.LogID == 0 {
			return out, errors.New("no log directory for the gate; set the input's log_dir")
		}
		logDir = filepath.Join(d.Paths.Runs, "gates", fmt.Sprintf("%d", h.LogID))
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
		Logf: func(format string, a ...any) { d.logf(h.Prefix+": "+format, a...) }}
	load.Probe = &liveLoadProbe{Probe: probe, lw: load, cfg: d.Config}
	load.Probe.(*liveLoadProbe).refresh()
	load.OnWait = func(l float64) {
		if h.OnLoadWait != nil {
			h.OnLoadWait(l)
		}
		d.logf("%s: waiting for load (%.2f > gate_max_load %g)", h.Prefix, l, load.Max)
	}
	if in.NoLoadWait {
		load = nil
	}
	req := gate.Request{
		Options: gate.Options{
			Host: d.Host, Fallback: host.NewExec(), Dir: dir, Cmds: in.Cmds, ChangedFiles: in.ChangedFiles, LogDir: logDir,
			Env: env, ExtraEnv: cfg.GateEnv, SpareProcesses: cfg.SpareProcessRegexps(), Timeout: cfg.GateTimeout.Duration,
			Nice: cfg.GateNice, Label: lbl, TestReports: cfg.TestReports, Probe: probe, NarrowFirst: in.NarrowFirst,
			ReapGrace: d.ReapGrace, ReapPoll: d.ReapPoll, OnRerun: h.OnRerun,
		},
		Now:        d.Now,
		Load:       load,
		Slot:       h.Slot,
		OnAcquired: h.OnAcquired,
		Leftovers:  h.Leftovers,
		Record:     h.Record,
		Triage:     h.Triage,
	}
	if h.Triage != nil {
		co, err := gate.Check(ctx, req)
		return ran{Result: co.Result, Triage: co.Triage}, err
	}
	ro, err := integrate.Run(ctx, req, h.Rerun, cfg.Rerun)
	return ran{Result: ro.Result, Rerun: ro.Rerun}, err
}

// waitPower returns once d.GatePower holds no gate, or with ctx's error when ctx ends first.
func waitPower(ctx context.Context, d Deps, prefix string) error {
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
			d.logf("%s: waiting: %s", prefix, reason)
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

// triage is the gate.Triage of the gate command id of in: its run on the starting point runs
// in a throwaway worktree at in.Triage.Base, which it removes.
func triage(d Deps, in Input, id int64) *gate.Triage {
	cfg := d.Config()
	return &gate.Triage{
		Rerun:     cfg.GateRerun,
		CheckBase: cfg.GateCheckBase,
		Narrow:    cfg.Rerun,
		BaseDir: func(ctx context.Context) (string, func(), error) {
			if in.Triage.Base == "" {
				return "", nil, errors.New("the task has no recorded starting point")
			}
			home := d.Home
			if home == "" {
				var err error
				if home, err = os.UserHomeDir(); err != nil {
					return "", nil, fmt.Errorf("no home directory for the default worktree root; set worktree_root: %w", err)
				}
			}
			parent := filepath.Join(cfg.Worktrees(d.Paths.Root, home), ".base", in.TaskID)
			wt, err := integrate.Add(ctx, d.Paths.Root, parent, fmt.Sprintf("gate-%d-", id), in.Triage.Base, nil)
			if err != nil {
				return "", nil, fmt.Errorf("create base worktree: %w", err)
			}
			return wt.Dir(), func() {
				// Remove even when ctx is done, so nothing is left behind.
				if err := wt.Remove(context.WithoutCancel(ctx)); err != nil {
					d.logf("gate %d: warning: removing the temporary base worktree failed: %v; run `git worktree remove --force %s`", id, err, wt.Dir())
				}
			}, nil
		},
	}
}

// TriageRun is a run of a gate command's triage that left processes behind: its step ("triage
// rerun", "triage rerun 2" or "triage base") and its result.
type TriageRun struct {
	Step   string      `json:"step"`
	Result gate.Result `json:"result"`
}

// triageLeftovers keeps the triage runs that left processes behind, for the task to record.
type triageLeftovers []TriageRun

func (l *triageLeftovers) RecordLeftovers(_ context.Context, step string, g gate.Result) error {
	if step != "gate" && slices.ContainsFunc(g.Commands, func(c gate.CmdResult) bool { return len(c.Leftover) > 0 }) {
		*l = append(*l, TriageRun{Step: step, Result: g})
	}
	return nil
}

// resultFile is the result file of a gate command: the gate result with its CPU time, which
// the gate result's own JSON leaves out, and what its triage found.
type resultFile struct {
	gate.Result
	CPUNanos int64       `json:"cpu_ns,omitempty"`
	CPUKnown bool        `json:"cpu_known,omitempty"`
	Triage   *triageFile `json:"triage,omitempty"`
}

// triageFile is gate.TriageOutcome in a result file, with the gate's first run.
type triageFile struct {
	Ran             resultFile                  `json:"ran"`
	Gate            resultFile                  `json:"gate"`
	Flaky           []string                    `json:"flaky,omitempty"`
	FlakyTests      map[string][]string         `json:"flaky_tests,omitempty"`
	FlakyRuns       []gate.FlakyRun             `json:"flaky_runs,omitempty"`
	Load            []string                    `json:"load,omitempty"`
	ThirdRun        []string                    `json:"third_run,omitempty"`
	Failed          []int                       `json:"failed,omitempty"`
	Unstarted       []int                       `json:"unstarted,omitempty"`
	RealTests       map[int][]string            `json:"real_tests,omitempty"`
	Base            resultFile                  `json:"base"`
	BaseErr         string                      `json:"base_err,omitempty"`
	TestComparisons map[int]gate.TestComparison `json:"test_comparisons,omitempty"`
	EnvMissing      *gate.EnvMissing            `json:"env_missing,omitempty"`
	Leftovers       []TriageRun                 `json:"leftovers,omitempty"`
}

func newResultFile(g gate.Result) resultFile {
	return resultFile{Result: g, CPUNanos: int64(g.CPU), CPUKnown: g.CPUKnown}
}

// result is the gate result f holds, with its CPU time restored.
func (f resultFile) result() gate.Result {
	g := f.Result
	g.CPU, g.CPUKnown = time.Duration(f.CPUNanos), f.CPUKnown
	return g
}

// Triaged is what the triage of a gate command found.
type Triaged struct {
	Ran gate.Result // the gate's first run, before its re-runs
	// Outcome is what triage found. Outcome.Gate is the command's result with Input.Triage;
	// without it the command's result is that of rerunResult.
	Outcome gate.TriageOutcome
	// Leftovers are the triage runs that left processes behind, in order.
	Leftovers []TriageRun
}

// triaged is the Triaged f holds.
func (f *triageFile) triaged() *Triaged {
	if f == nil {
		return nil
	}
	to := gate.TriageOutcome{
		Gate: f.Gate.result(), Flaky: f.Flaky, FlakyTests: f.FlakyTests, FlakyRuns: f.FlakyRuns, Load: f.Load, ThirdRun: f.ThirdRun,
		Failed: f.Failed, Unstarted: f.Unstarted, RealTests: f.RealTests, Base: f.Base.result(),
		TestComparisons: f.TestComparisons, EnvMissing: f.EnvMissing,
	}
	if f.BaseErr != "" {
		to.BaseErr = errors.New(f.BaseErr)
	}
	return &Triaged{Ran: f.Ran.result(), Outcome: to, Leftovers: f.Leftovers}
}

// writeResult writes g as JSON to path, creating its directory.
func writeResult(path string, g, ran gate.Result, to *gate.TriageOutcome, left []TriageRun) error {
	f := newResultFile(g)
	if to != nil {
		f.Triage = &triageFile{
			Ran: newResultFile(ran), Gate: newResultFile(to.Gate), Flaky: to.Flaky, FlakyTests: to.FlakyTests,
			FlakyRuns: to.FlakyRuns, Load: to.Load, ThirdRun: to.ThirdRun, Failed: to.Failed, Unstarted: to.Unstarted, RealTests: to.RealTests,
			Base: newResultFile(to.Base), TestComparisons: to.TestComparisons, EnvMissing: to.EnvMissing,
			Leftovers: left,
		}
		if to.BaseErr != nil {
			f.Triage.BaseErr = to.BaseErr.Error()
		}
	}
	b, err := json.MarshalIndent(f, "", "  ")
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
	g, _, state, reason, err := ResultTriaged(ctx, s, id)
	return g, state, reason, err
}

// ResultTriaged is Result with what the command's triage found; nil when it did not triage, as no
// command failed.
func ResultTriaged(ctx context.Context, s *store.Store, id int64) (gate.Result, *Triaged, string, string, error) {
	c, err := s.CommandByID(ctx, id)
	if err != nil {
		return gate.Result{}, nil, "", "", err
	}
	if !ended(c.State) {
		return gate.Result{}, nil, c.State, "", fmt.Errorf("read the result of gate command %d: it is %s, not ended; wait for it with Await", id, c.State)
	}
	if c.State == store.CommandSkipped {
		return gate.Result{}, nil, c.State, c.Outcome, nil
	}
	if c.ResultRef == "" {
		return gate.Result{}, nil, c.State, c.Outcome, fmt.Errorf("read the result of gate command %d: it ended %s with no result file; queue the gate again", id, c.State)
	}
	b, err := os.ReadFile(c.ResultRef)
	if err != nil {
		return gate.Result{}, nil, c.State, c.Outcome, fmt.Errorf("read the result of gate command %d: %w; queue the gate again", id, err)
	}
	var f resultFile
	if err := json.Unmarshal(b, &f); err != nil {
		return gate.Result{}, nil, c.State, c.Outcome, fmt.Errorf("read the result of gate command %d: %s is not a gate result: %w; queue the gate again", id, c.ResultRef, err)
	}
	return f.result(), f.Triage.triaged(), c.State, c.Outcome, nil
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

// passedOnRerun is the reason of a gate whose failing commands cmds passed on their re-run.
func passedOnRerun(cmds []string) string {
	return "the failing commands passed on a re-run: " + strings.Join(cmds, ", ")
}
