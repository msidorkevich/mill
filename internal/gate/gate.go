// Package gate runs a task's checks in its worktree (TP3).
//
// A gate passes only when every command ran and exited 0. A command that could not run,
// timed out, or a gate with no commands at all, is a failure (P3).
package gate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/sysload"
)

// CmdResult is the outcome of one gate command.
type CmdResult struct {
	Cmd     string `json:"cmd"`
	Exit    int    `json:"exit"`            // -1 when it did not run to completion
	Error   string `json:"error,omitempty"` // why it could not run, or timed out
	LogPath string `json:"log_path"`
	Tail    string `json:"tail"` // last lines of output, for findings and the verifier
	// Tests is the structured result of the test reports the command wrote to ReportDir;
	// nil when it wrote none that could be read.
	Tests *TestReport `json:"tests,omitempty"`
	// ReportDir is the empty directory the command got as MILL_TEST_REPORT_DIR; empty when
	// it could not be created.
	ReportDir string `json:"report_dir,omitempty"`
	// Note says where the command ran when the gate's host could not start it, and why
	// leftover processes could not be checked.
	Note string `json:"note,omitempty"`
	// Leftover names the processes the command left running, which the gate killed.
	Leftover []string `json:"leftover,omitempty"`
	// StartFailed is true when no host could start the command, so it never ran: a re-run
	// or a run on the task's starting point says nothing about it.
	StartFailed bool `json:"start_failed,omitempty"`
	// Skipped is true when the command did not run because a task check failed first (see
	// Options.NarrowFirst). A skipped command never counts as passed.
	Skipped bool `json:"skipped,omitempty"`
	// CPU is the user plus system CPU time of the command as the host reported it. It holds
	// only when CPUKnown is true. It is not part of the stored JSON.
	CPU      time.Duration `json:"-"`
	CPUKnown bool          `json:"-"`
}

// Passed reports whether the command ran and exited 0.
func (c CmdResult) Passed() bool { return !c.Skipped && c.Error == "" && c.Exit == 0 }

// Result is the outcome of a gate run.
type Result struct {
	Passed   bool        `json:"passed"`
	Reason   string      `json:"reason,omitempty"`
	Commands []CmdResult `json:"commands"`
	// CPU is the CPU time of the gate: the sum of the CPU time of the commands that ran. It
	// holds only when CPUKnown is true, which needs at least one command that ran and the CPU
	// time of every command that ran. It is not part of the stored JSON.
	CPU      time.Duration `json:"-"`
	CPUKnown bool          `json:"-"`
}

// Options configure a gate run.
type Options struct {
	Host host.Host
	// Fallback runs a command Host could not start twice (e.g. the exec host); nil, or the
	// same kind of host as Host, means none.
	Fallback host.Host
	Dir      string   // the worktree
	Cmds     []string // check_cmd first, then the task's checks; empty entries are skipped
	// NarrowFirst is how many of the last entries of Cmds (the task's checks) run first. When
	// one of them fails, the other commands do not run: they are recorded as Skipped. Zero
	// runs every command in order.
	NarrowFirst int
	LogDir      string   // gate-<i>.log files are written here; never overwritten
	Env         []string // complete environment for the commands
	// ExtraEnv lists NAME=VALUE entries (gate_env) added to Env for the commands: a VALUE is
	// appended after a single space to a NAME Env already has, otherwise NAME=VALUE is added.
	ExtraEnv []string
	// ChangedFiles lists the files the task changed. When it is not nil (empty included), the
	// gate writes them to changedFilesName in LogDir and every command gets ChangedFilesEnv.
	// nil means no list: the commands do not see the variable.
	ChangedFiles []string
	Timeout      time.Duration // per command
	Nice         int           // > 0 runs each command under `nice -n Nice`; 0 runs it unchanged
	// Label names the gate's commands on the host (a herdr tab): command i is "<Label> <i>".
	// Empty means "gate".
	Label string
	// OnRerun, when set, is called with the step text (see RerunStep) before a re-run of
	// failed tests starts and with "" when it ended, however it ended. An error of it ends
	// the gate with that error.
	OnRerun func(ctx context.Context, step string) error
	// TestReports lists globs, relative to Dir, of report files to read after each command
	// (test_reports); * and ? match within a path segment, ** matches any number of them.
	TestReports []string
	// ReapGrace and ReapPoll time the killing of a command's leftover processes; zero means
	// host.ReapGrace and host.ReapPoll.
	ReapGrace time.Duration
	ReapPoll  time.Duration
	// SpareProcesses (spare_processes) match the command lines of leftover processes the gate
	// leaves running: they are neither killed nor reported as leftovers. Empty means none.
	SpareProcesses []*regexp.Regexp
	// Probe, when set, is read just before each command starts: the 1-minute load and the
	// swap used / RAM go in the first line of the command's log (see LoadLinePrefix). Tail
	// leaves that line out.
	Probe sysload.Probe
	// reap replaces the reaping of leftovers, rules or not; nil means host.ReapMarkedExcept.
	reap func(marker string, grace, poll time.Duration) ([]host.Leftover, error)
}

// ReportDirEnv names the environment variable that tells a gate command where to write
// its test reports.
const ReportDirEnv = "MILL_TEST_REPORT_DIR"

// ChangedFilesEnv names the environment variable that tells a gate command which file
// lists the task's changed files.
const ChangedFilesEnv = "MILL_GATE_CHANGED_FILES"

// changedFilesName is the file in Options.LogDir that ChangedFilesEnv points at.
const changedFilesName = "changed-files.txt"

// TailLines and TailBytes bound how much output is kept for findings.
const (
	TailLines = 40
	TailBytes = 4000
)

// LoadLinePrefix starts the line a gate with Options.Probe writes at the top of each
// command's log.
const LoadLinePrefix = "mill: at start: "

// SkippedReason is the Error of a command skipped because a task check failed.
const SkippedReason = "skipped: a task check failed"

// gateCmd is one non-empty entry of Options.Cmds: pos is its 1-based position among them,
// which numbers its log (gate-<pos>.log).
type gateCmd struct {
	pos    int
	cmd    string
	narrow bool // one of the last Options.NarrowFirst entries of Cmds
}

// gateCmds returns the non-empty entries of o.Cmds in order.
func gateCmds(o Options) []gateCmd {
	var out []gateCmd
	for k, c := range o.Cmds {
		if strings.TrimSpace(c) != "" {
			out = append(out, gateCmd{pos: len(out) + 1, cmd: c, narrow: k >= len(o.Cmds)-o.NarrowFirst})
		}
	}
	return out
}

// Run executes every command, even after a failure, so findings show the full picture. With
// o.NarrowFirst set, the task's checks run first, and when one of them fails the other
// commands are skipped. Result.Commands keeps the order of o.Cmds either way.
func Run(ctx context.Context, o Options) Result {
	cmds := gateCmds(o)
	if len(cmds) == 0 {
		return Result{Passed: false, Reason: "no checks configured: set check_cmd in .mill/config.toml or add checks to the task", Commands: []CmdResult{}}
	}
	return runCmds(ctx, o, cmds)
}

// runCmds runs cmds, the narrow ones first when o.NarrowFirst is set; see Run.
func runCmds(ctx context.Context, o Options, cmds []gateCmd) Result {
	changed, err := writeChangedFiles(o)
	if err != nil {
		return Result{Passed: false, Reason: fmt.Sprintf("could not write %s: %v; check LogDir %s", changedFilesName, err, o.LogDir), Commands: []CmdResult{}}
	}
	order := make([]int, 0, len(cmds)) // indexes into cmds in run order
	if o.NarrowFirst > 0 {
		for k, c := range cmds {
			if c.narrow {
				order = append(order, k)
			}
		}
		for k, c := range cmds {
			if !c.narrow {
				order = append(order, k)
			}
		}
	} else {
		for k := range cmds {
			order = append(order, k)
		}
	}
	results := make([]*CmdResult, len(cmds))
	interrupted, narrowFailed := false, false
	for _, k := range order {
		c := cmds[k]
		if narrowFailed && !c.narrow {
			results[k] = &CmdResult{Cmd: c.cmd, Exit: -1, Error: SkippedReason, Skipped: true}
			continue
		}
		cr := runOne(ctx, o, c.pos, c.cmd, changed)
		results[k] = &cr
		if c.narrow && !cr.Passed() {
			narrowFailed = true
		}
		if ctx.Err() != nil {
			interrupted = true
			break
		}
	}
	res := Result{Passed: true}
	for _, cr := range results {
		if cr == nil {
			continue
		}
		if !cr.Passed() {
			res.Passed = false
		}
		res.Commands = append(res.Commands, *cr)
	}
	res.CPU, res.CPUKnown = commandsCPU(res.Commands)
	switch {
	case interrupted:
		res.Passed = false
		res.Reason = "gate interrupted"
	case !res.Passed:
		res.Reason = failReason(res.Commands)
	}
	return res
}

// writeChangedFiles writes o.ChangedFiles, sorted and one per line, to changedFilesName in
// o.LogDir and returns the file's absolute path; "" when o.ChangedFiles is nil.
func writeChangedFiles(o Options) (string, error) {
	if o.ChangedFiles == nil {
		return "", nil
	}
	path, err := filepath.Abs(filepath.Join(o.LogDir, changedFilesName))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", err
	}
	var b strings.Builder
	for _, f := range slices.Sorted(slices.Values(o.ChangedFiles)) {
		b.WriteString(f + "\n")
	}
	if err := os.WriteFile(path, []byte(b.String()), 0o644); err != nil {
		return "", err
	}
	return path, nil
}

// commandsCPU sums the CPU time of the commands that ran. It is unknown when no command ran
// or when any command that ran has no CPU time: a partial sum would pass for the whole.
func commandsCPU(cmds []CmdResult) (total time.Duration, known bool) {
	for _, c := range cmds {
		if c.Skipped || c.StartFailed {
			continue
		}
		if !c.CPUKnown {
			return 0, false
		}
		total += c.CPU
		known = true
	}
	return total, known
}

// failReason names the failed commands of cmds, then the skipped ones.
func failReason(cmds []CmdResult) string {
	var failed, skipped []string
	for _, c := range cmds {
		switch {
		case c.Skipped:
			skipped = append(skipped, c.Cmd)
		case !c.Passed():
			failed = append(failed, c.Cmd)
		}
	}
	reason := "failed: " + strings.Join(failed, "; ")
	if len(skipped) > 0 {
		reason += "; skipped: " + strings.Join(skipped, "; ")
	}
	return reason
}

// runOne runs command i and then, however it ended, kills the processes it left behind.
func runOne(ctx context.Context, o Options, i int, cmd, changed string) CmdResult {
	// The marker must hold no whitespace: macOS lists environments space-separated, so a
	// marker with a space in it would never be found.
	marker := host.NewMarker("gate", strings.Join(strings.Fields(label(o)), "-"), strconv.Itoa(i))
	cr, startedAt, started := runMarked(ctx, o, i, cmd, marker, changed)
	reapLeftovers(o, marker, &cr)
	// Read the reports only once the command and anything it left behind are gone.
	if !started {
		return cr
	}
	var files []reportFile
	var notes []string
	if cr.ReportDir != "" {
		files, notes = reportDirFiles(cr.ReportDir)
	}
	// Report files from before the command started belong to an earlier run.
	rels, more := globFiles(o.Dir, o.TestReports, startedAt)
	notes = append(notes, more...)
	for _, rel := range rels {
		files = append(files, reportFile{Path: filepath.Join(o.Dir, filepath.FromSlash(rel)), Name: rel})
	}
	var rnotes []string
	cr.Tests, rnotes = readReportFiles(files)
	for _, n := range append(notes, rnotes...) {
		addNote(&cr, n)
	}
	return cr
}

// runMarked runs command i; started is false when no host could start it. startedAt is the
// time just before the command was started. changed is the changed-files list the command is
// told about, or "" for none.
func runMarked(ctx context.Context, o Options, i int, cmd, marker, changed string) (cr CmdResult, startedAt time.Time, started bool) {
	cr = CmdResult{Cmd: cmd, Exit: -1, LogPath: uniqueLog(o.LogDir, i)}
	env := withoutVar(withExtraEnv(o.Env, o.ExtraEnv), ReportDirEnv)
	env = withoutVar(env, ChangedFilesEnv)
	if changed != "" {
		env = append(env, ChangedFilesEnv+"="+changed)
	}
	dir, derr := makeReportDir(cr.LogPath)
	if derr != nil {
		defer addNote(&cr, fmt.Sprintf("could not create the test reports directory, ran without %s: %v", ReportDirEnv, derr))
	} else {
		cr.ReportDir = dir
		env = append(env, ReportDirEnv+"="+dir)
	}
	cctx, cancel := context.WithTimeout(ctx, o.Timeout)
	defer cancel()
	// Merge stderr into stdout so the log reads in order.
	script := "exec 2>&1\n"
	if o.Probe != nil {
		script += "printf '%s\\n' " + shQuote(loadLine(o.Probe)) + "\n"
	}
	argv := []string{"/bin/sh", "-c", script + cmd}
	if o.Nice > 0 {
		argv = append([]string{"nice", "-n", strconv.Itoa(o.Nice)}, argv...)
	}
	startedAt = time.Now()
	h, note, err := start(cctx, o, host.ProcSpec{
		Name:       fmt.Sprintf("%s %d", label(o), i),
		Argv:       argv,
		Dir:        o.Dir,
		Env:        host.WithMarker(env, marker),
		StdoutPath: cr.LogPath,
	})
	cr.Note = note
	if err != nil {
		cr.Error = "could not run: " + err.Error()
		cr.StartFailed = ctx.Err() == nil && !errors.Is(cctx.Err(), context.DeadlineExceeded)
		return cr, startedAt, false
	}
	ex, err := h.Wait()
	cr.CPU, cr.CPUKnown = ex.CPUTime()
	cr.Tail = tail(cr.LogPath)
	switch {
	case err != nil:
		cr.Error = "could not run: " + err.Error()
	case errors.Is(cctx.Err(), context.DeadlineExceeded):
		cr.Error = fmt.Sprintf("timed out after %s", o.Timeout)
	case ctx.Err() != nil:
		cr.Error = "interrupted"
	case ex.Signaled:
		cr.Error = "killed by a signal"
	default:
		cr.Exit = ex.Code
	}
	return cr, startedAt, true
}

// reportDirFor returns the reports directory that goes with a gate log:
// gate-<i>.log -> gate-<i>.reports, gate-<i>.<k>.log -> gate-<i>.<k>.reports.
func reportDirFor(logPath string) string {
	return strings.TrimSuffix(logPath, ".log") + ".reports"
}

// makeReportDir creates the empty reports directory for logPath and returns its absolute
// path. It creates the log directory if it is missing (the host would create it for the
// log anyway), and fails rather than reuse a reports directory that already exists.
func makeReportDir(logPath string) (string, error) {
	dir, err := filepath.Abs(reportDirFor(logPath))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(dir), 0o755); err != nil {
		return "", err
	}
	if err := os.Mkdir(dir, 0o755); err != nil {
		return "", err
	}
	return dir, nil
}

// withExtraEnv returns a copy of env with each NAME=VALUE entry of extra applied: VALUE is
// appended after a single space to a NAME env already has (or replaces an empty value),
// otherwise NAME=VALUE is added. env itself is never modified.
func withExtraEnv(env, extra []string) []string {
	out := append(make([]string, 0, len(env)+len(extra)), env...)
	for _, e := range extra {
		name, value, _ := strings.Cut(e, "=")
		i := slices.IndexFunc(out, func(kv string) bool { return strings.HasPrefix(kv, name+"=") })
		if i < 0 {
			out = append(out, name+"="+value)
			continue
		}
		if old := strings.TrimPrefix(out[i], name+"="); strings.TrimSpace(old) != "" {
			value = old + " " + value
		}
		out[i] = name + "=" + value
	}
	return out
}

// withoutVar returns env without any entry for the variable name.
func withoutVar(env []string, name string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		if !strings.HasPrefix(kv, name+"=") {
			out = append(out, kv)
		}
	}
	return out
}

// reapLeftovers kills the processes still carrying marker and records them in cr and its
// log; those matching o.SpareProcesses are left running and only named once in the log.
// cr.Tail is left alone, so findings show only the command's own output.
func reapLeftovers(o Options, marker string, cr *CmdResult) {
	grace, poll := o.ReapGrace, o.ReapPoll
	if grace == 0 {
		grace = host.ReapGrace
	}
	if poll == 0 {
		poll = host.ReapPoll
	}
	var found, spared []host.Leftover
	var err error
	if o.reap != nil {
		found, err = o.reap(marker, grace, poll)
	} else {
		found, spared, err = host.ReapMarkedExcept(marker, spareFunc(o.SpareProcesses), grace, poll)
	}
	if len(spared) > 0 {
		line := fmt.Sprintf("mill: left %d spared process(es) running (spare_processes): %s", len(spared), host.FormatLeftovers(spared))
		if aerr := appendLine(cr.LogPath, line); aerr != nil {
			addNote(cr, fmt.Sprintf("%s; could not add that to the log: %v", line, aerr))
		}
	}
	if err != nil {
		addNote(cr, "could not check for leftover processes: "+err.Error())
		return
	}
	if len(found) == 0 {
		return
	}
	names := host.FormatLeftovers(found)
	cr.Leftover = strings.Split(names, ", ")
	line := fmt.Sprintf("mill: killed %d leftover process(es) started by the gate command: %s", len(found), names)
	if err := appendLine(cr.LogPath, line); err != nil {
		addNote(cr, fmt.Sprintf("%s; could not add that to the log: %v", line, err))
	}
}

// spareFunc returns whether a leftover's command line matches one of rules; nil when there
// are no rules. A process whose command line cannot be read is not spared.
func spareFunc(rules []*regexp.Regexp) func(host.Leftover) bool {
	if len(rules) == 0 {
		return nil
	}
	return func(l host.Leftover) bool {
		cmdline, err := host.CommandLine(l.PID)
		if err != nil || cmdline == "" {
			return false
		}
		return slices.ContainsFunc(rules, func(re *regexp.Regexp) bool { return re != nil && re.MatchString(cmdline) })
	}
}

func addNote(cr *CmdResult, note string) {
	if cr.Note != "" {
		note = cr.Note + "; " + note
	}
	cr.Note = note
}

// appendLine adds line to the file at path as a line of its own, creating the file if needed.
func appendLine(path, line string) (err error) {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if len(b) > 0 && b[len(b)-1] != '\n' {
		line = "\n" + line
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, f.Close()) }()
	_, err = f.WriteString(line + "\n")
	return err
}

// label is the name prefix of o's commands.
func label(o Options) string {
	if strings.TrimSpace(o.Label) == "" {
		return "gate"
	}
	return o.Label
}

// start starts spec on o.Host. A start failure is retried once on the same host; when that
// fails too, the command runs on the fallback host and note says so. A failed start never
// ran the command.
func start(ctx context.Context, o Options, spec host.ProcSpec) (h host.Handle, note string, err error) {
	h, err = o.Host.Start(ctx, spec)
	if err == nil || ctx.Err() != nil {
		return h, "", err
	}
	if h, err = o.Host.Start(ctx, spec); err == nil || ctx.Err() != nil {
		return h, "", err
	}
	fb := o.Fallback
	if fb == nil || fb.Name() == o.Host.Name() {
		return nil, "", err
	}
	note = fmt.Sprintf("%s could not start it (twice: %v); ran on %s", o.Host.Name(), err, fb.Name())
	h, ferr := fb.Start(ctx, spec)
	if ferr != nil {
		return nil, note, fmt.Errorf("%s could not start it (twice: %v), nor could %s: %w", o.Host.Name(), err, fb.Name(), ferr)
	}
	return h, note, nil
}

// uniqueLog returns <dir>/gate-<i>.log, or gate-<i>.<k>.log if that or its reports
// directory exists (TP3: never overwrite an earlier run's output).
func uniqueLog(dir string, i int) string {
	p := filepath.Join(dir, fmt.Sprintf("gate-%d.log", i))
	for k := 2; ; k++ {
		if !exists(p) && !exists(reportDirFor(p)) {
			return p
		}
		p = filepath.Join(dir, fmt.Sprintf("gate-%d.%d.log", i, k))
	}
}

// exists reports whether something may be at path: only a definite "does not exist" is no.
func exists(path string) bool {
	_, err := os.Stat(path)
	return !errors.Is(err, os.ErrNotExist)
}

// loadLine reads p and returns the log line recording the 1-minute load and the swap used
// against the RAM; a reading that fails is named with its error.
func loadLine(p sysload.Probe) string {
	load := "load (1 min) unknown"
	if l, err := p.Load1(); err != nil {
		load += fmt.Sprintf(" (%v)", err)
	} else {
		load = fmt.Sprintf("load (1 min) %.2f on %d CPUs", l, p.CPUs())
	}
	mem := "swap used unknown"
	if m, err := p.Memory(); err != nil {
		mem += fmt.Sprintf(" (%v)", err)
	} else {
		mem = fmt.Sprintf("swap used %s / RAM %s (%s available)", sysload.FormatBytes(m.SwapUsed), sysload.FormatBytes(m.TotalRAM), sysload.FormatBytes(m.Available))
	}
	return LoadLinePrefix + load + ", " + mem
}

// shQuote quotes s for /bin/sh as one word.
func shQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// tail returns the last lines of the log at path, without the load line at its top.
func tail(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return ""
	}
	size := info.Size()
	begin, err := tailBegin(f, size)
	if err != nil {
		return ""
	}
	// Read backwards from the end in fixed-size chunks until the window holds TailBytes or
	// TailLines whole lines, or the start of the output is reached.
	var buf []byte
	for off := size; off > begin; {
		chunk := make([]byte, min(int64(tailChunk), off-begin))
		off -= int64(len(chunk))
		if _, err := f.ReadAt(chunk, off); err != nil {
			return ""
		}
		buf = append(chunk, buf...)
		if len(buf) >= TailBytes || bytes.Count(bytes.TrimRight(buf, "\n"), []byte("\n")) >= TailLines {
			break
		}
	}
	if len(buf) > TailBytes {
		buf = buf[len(buf)-TailBytes:]
	}
	lines := strings.Split(strings.TrimRight(string(buf), "\n"), "\n")
	if len(lines) > TailLines {
		lines = lines[len(lines)-TailLines:]
	}
	return strings.Join(lines, "\n")
}

// tailChunk is how many bytes tail reads at a time.
const tailChunk = 4096

// tailBegin returns the offset the output in f starts at: after the load line when the log
// starts with one, the end of the file when that line has no newline.
func tailBegin(f *os.File, size int64) (int64, error) {
	head := make([]byte, min(int64(len(LoadLinePrefix)), size))
	if _, err := f.ReadAt(head, 0); err != nil {
		return 0, err
	}
	if string(head) != LoadLinePrefix {
		return 0, nil
	}
	chunk := make([]byte, tailChunk)
	for off := int64(len(head)); off < size; {
		n := min(int64(tailChunk), size-off)
		if _, err := f.ReadAt(chunk[:n], off); err != nil {
			return 0, err
		}
		if i := bytes.IndexByte(chunk[:n], '\n'); i >= 0 {
			return off + int64(i) + 1, nil
		}
		off += n
	}
	return size, nil
}
