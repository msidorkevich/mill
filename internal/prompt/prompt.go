// Package prompt builds the implementer and verifier prompts, their output schemas, and
// parses their outputs (TP2, TP4).
//
// Each agent gets only what it needs (P2). The verifier never sees the implementer's
// transcript: it gets the task, the diff and the gate results.
package prompt

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
	"github.com/msidorkevich/mill/internal/strx"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// ImplementerSchema is the JSON Schema the implementer's final output must match.
var ImplementerSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "summary": {"type": "string", "description": "What you changed and why, in a few sentences."},
    "files_changed": {"type": "array", "items": {"type": "string"}},
    "notes": {"type": "string", "description": "Anything the reviewer should know: assumptions, follow-ups, open questions."},
    "needs_decision": {"type": "boolean", "description": "True only when the task cannot go on without a decision of the operator, such as files outside the task's owns or contradicting requirements; the summary then says what has to be decided."}
  },
  "required": ["summary", "files_changed", "notes", "needs_decision"],
  "additionalProperties": false
}`)

// VerifierSchema is the JSON Schema the verifier's final output must match.
var VerifierSchema = json.RawMessage(`{
  "type": "object",
  "properties": {
    "verdict": {"type": "string", "enum": ["pass", "fail"]},
    "summary": {"type": "string"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "properties": {
          "file": {"type": "string"},
          "line": {"type": "integer", "minimum": 0},
          "issue": {"type": "string"},
          "blocking": {"type": "boolean", "description": "True when an acceptance criterion is not met or the change has a bug; false for anything else worth doing later."},
          "gate_required": {"type": "boolean", "description": "True only when the sole problem is that a change the gate needs is outside the files the task owns."}
        },
        "required": ["file", "line", "issue", "blocking"],
        "additionalProperties": false
      }
    }
  },
  "required": ["verdict", "summary", "findings"],
  "additionalProperties": false
}`)

// ImplementerOutput is the implementer's structured result.
type ImplementerOutput struct {
	Summary      string   `json:"summary"`
	FilesChanged []string `json:"files_changed"`
	Notes        string   `json:"notes"`
	// NeedsDecision says the task cannot go on without a decision of the operator.
	NeedsDecision bool `json:"needs_decision"`
}

// Finding is one problem to fix in the next attempt.
type Finding struct {
	Source string `json:"source"` // gate, verifier, ci, mill, operator
	File   string `json:"file,omitempty"`
	Line   int    `json:"line,omitempty"`
	Issue  string `json:"issue"`
	// NonBlocking marks a verifier finding that does not fail the verdict: it is worth doing
	// later.
	NonBlocking bool `json:"non_blocking,omitempty"`
	// GateRequired marks a verifier finding about a file that is outside the task's owns
	// but whose change the gate needs.
	GateRequired bool `json:"gate_required,omitempty"`
	// Commit is the commit CI tested, set on ci findings.
	Commit string `json:"commit,omitempty"`
}

// AttemptFindings are the findings one attempt of a task reported.
type AttemptFindings struct {
	Attempt  int
	Findings []Finding
}

func (f Finding) String() string {
	loc := ""
	switch {
	case f.File != "" && f.Line > 0:
		loc = fmt.Sprintf("%s:%d: ", f.File, f.Line)
	case f.File != "":
		loc = f.File + ": "
	}
	mark := ""
	if f.NonBlocking {
		mark = " (non-blocking)"
	}
	return fmt.Sprintf("[%s] %s%s%s", f.Source, loc, f.Issue, mark)
}

// VerifierOutput is the verifier's structured result.
type VerifierOutput struct {
	Verdict  string    `json:"verdict"`
	Summary  string    `json:"summary"`
	Findings []Finding `json:"findings"`
}

// ParseImplementer decodes and checks the implementer's output.
func ParseImplementer(raw json.RawMessage) (ImplementerOutput, error) {
	var o ImplementerOutput
	if err := json.Unmarshal(raw, &o); err != nil {
		return o, fmt.Errorf("implementer output is not valid JSON: %w", err)
	}
	if strings.TrimSpace(o.Summary) == "" {
		return o, errors.New("implementer output has no summary")
	}
	return o, nil
}

// ParseVerifier decodes and checks the verifier's output. A fail verdict must carry at
// least one finding; every finding must name a file and an issue (TP4).
//
// The verdict is then made to agree with its findings' blocking marks. An unmarked finding
// is blocking in a fail verdict and non-blocking in a pass verdict. A verdict is fail when
// a finding is blocking and pass otherwise; either way it keeps its findings.
func ParseVerifier(raw json.RawMessage) (VerifierOutput, error) {
	var o VerifierOutput
	if err := json.Unmarshal(raw, &o); err != nil {
		return o, fmt.Errorf("verifier output is not valid JSON: %w", err)
	}
	if o.Verdict != "pass" && o.Verdict != "fail" {
		return o, fmt.Errorf("verifier verdict must be pass or fail, got %q", o.Verdict)
	}
	for i := range o.Findings {
		o.Findings[i].Source = "verifier"
		if strings.TrimSpace(o.Findings[i].File) == "" || strings.TrimSpace(o.Findings[i].Issue) == "" {
			return o, fmt.Errorf("verifier finding %d must name a file and an issue", i+1)
		}
	}
	if o.Verdict == "fail" && len(o.Findings) == 0 {
		return o, errors.New("verifier verdict is fail but it gave no findings")
	}
	var marks struct {
		Findings []struct {
			Blocking *bool `json:"blocking"`
		} `json:"findings"`
	}
	if err := json.Unmarshal(raw, &marks); err != nil {
		return o, fmt.Errorf("verifier output is not valid JSON: %w", err)
	}
	failed, blocking := o.Verdict == "fail", false
	for i, m := range marks.Findings {
		unmarked := m.Blocking == nil
		o.Findings[i].NonBlocking = unmarked && !failed || !unmarked && !*m.Blocking
		blocking = blocking || !o.Findings[i].NonBlocking
	}
	o.Verdict = "pass"
	if blocking {
		o.Verdict = "fail"
	}
	return o, nil
}

// ImplementerInput is everything the implementer (and fixer) prompt is built from.
type ImplementerInput struct {
	Task     taskspec.Spec
	CheckCmd string // the project gate (config check_cmd); the task's checks are in Task.Checks
	// RunsCheck (config implementer_runs_check) asks the agent to run check_cmd itself.
	RunsCheck bool
	// NarrowCheck (config narrow_check) is an example of running only the changed code's
	// tests; empty means none.
	NarrowCheck string
	// VerifyHint (config verify_hint) says how to verify the changes; empty means none.
	VerifyHint  string
	Attempt     int
	MaxAttempts int
	Findings    []Finding // from the previous attempt; empty on the first
	// Requests are the operator, merge-check and ci findings recorded after planning,
	// oldest first. They are part of the task's scope.
	Requests []Finding
	// EarlierFindings are the findings of the task's earlier attempts, in any order.
	EarlierFindings []AttemptFindings
	// PreviousNotes is the last text the previous attempt's agent wrote; empty when there
	// is none.
	PreviousNotes string
	// SiblingFiles are the files (ID and Owns) of the goal's other unfinished tasks; empty
	// when there are none.
	SiblingFiles []SiblingTask
	// SavedPatch is the uncommitted work the previous attempt left behind; nil when mill
	// saved none.
	SavedPatch *SavedPatch
}

// SavedPatchLimit is the most patch content a SavedPatch carries; callers cut the patch to
// this size and set Truncated.
const SavedPatchLimit = 64 << 10

// SavedPatch is the uncommitted work of an attempt that ended without committing. mill saved
// it and reset the worktree to the branch head.
type SavedPatch struct {
	Attempt   int      // the attempt that ended without committing
	Files     []string // files the patch changes
	Content   string   // the patch, possibly cut to SavedPatchLimit
	Truncated bool     // Content is the part of the patch that fits SavedPatchLimit
}

// Implementer builds the implementer prompt.
func Implementer(in ImplementerInput) string {
	var b strings.Builder
	t := in.Task
	fmt.Fprintf(&b, "You are implementing one task in this git worktree (your current directory). Attempt %d of %d.\n\n", in.Attempt, in.MaxAttempts)
	fmt.Fprintf(&b, "# Task %s: %s\n\nKind: %s\n\n## Spec\n%s\n\n", t.ID, t.Title, t.Kind, strings.TrimSpace(t.Spec))
	if len(t.Acceptance) > 0 {
		b.WriteString("## Acceptance criteria (an independent reviewer checks each one)\n")
		for _, a := range t.Acceptance {
			fmt.Fprintf(&b, "- %s\n", a)
		}
		b.WriteString("\n")
	}
	if len(t.Owns) > 0 {
		b.WriteString("## Files this task owns (stay within them unless the spec requires otherwise)\n")
		for _, o := range t.Owns {
			fmt.Fprintf(&b, "- %s\n", o)
		}
		b.WriteString("\n")
	}
	hasCI := hasCIRequest(in.Requests)
	if len(in.SiblingFiles) > 0 {
		b.WriteString("## Files other tasks of this goal own\n")
		for _, s := range in.SiblingFiles {
			fmt.Fprintf(&b, "- %s: %s\n", s.ID, strings.Join(s.Owns, ", "))
		}
		b.WriteString("\nDo not change these files, except one this task owns too. Documentation owned by another task is written by that task.")
		if hasCI {
			b.WriteString(" A change the CI failure above needs may be made in these files too.")
		}
		b.WriteString("\n\n")
	}
	if len(in.Requests) > 0 {
		instruction := "Keep the changes made for these requests and never revert them."
		if hasCI {
			instruction += " Changes the CI failure above needs may touch any file, including files another task of this goal owns; this wins over the rules about owned files."
		}
		writeRequests(&b, in.Requests, instruction)
	}
	writeChecks(&b, in.CheckCmd, t.Checks, in.RunsCheck, in.NarrowCheck, in.VerifyHint)
	// A finding that is also a request is already listed above.
	var findings []Finding
	for _, f := range in.Findings {
		if !slices.Contains(in.Requests, f) {
			findings = append(findings, f)
		}
	}
	if len(findings) > 0 {
		b.WriteString("## Findings from the previous attempt (fix every one)\n")
		b.WriteString("Your previous changes are already committed in this worktree; build on them.\n")
		for _, f := range findings {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		b.WriteString("\n")
	}
	writeEarlierFindings(&b, in)
	if in.SavedPatch != nil {
		writeSavedPatch(&b, in.SavedPatch)
	}
	if notes := strings.TrimSpace(in.PreviousNotes); notes != "" {
		fmt.Fprintf(&b, "## Where the previous attempt got to\n%s\n\nContinue from there instead of starting over.\n\n", notes)
	}
	b.WriteString("## Rules\n- Read the surrounding code first and match its style. Implement the spec and nothing more.\n- Add or update tests that prove each acceptance criterion.\n- Work only inside this directory. Do not run git commit, push, reset, checkout, rebase or branch: mill commits your changes.\n- A change outside the files the task owns is allowed only when the task's checks or check_cmd fail without it. Keep such a change minimal, ")
	if hasCI {
		b.WriteString("never make it in a file another task of the goal owns, except a change a CI failure listed above needs, ")
	} else {
		b.WriteString("never make it in a file another task of the goal owns, ")
	}
	b.WriteString("and explain it in your summary, which mill uses as the commit message: name the file and say why the gate needs it.\n- For long investigations, first state the cause you found and the fix you plan in a short message, before running long test runs.\n")
	b.WriteString(processRules)
	b.WriteString(`- When you are done, give your final answer as the structured output: summary, files_changed, notes, needs_decision.
- Set needs_decision to true only when the task cannot go on without a decision of the operator, such as files outside the task's owns or contradicting requirements; the summary then says what has to be decided.
`)
	return b.String()
}

// writeEarlierFindings writes the findings of the task's earlier attempts, newest attempt
// first. A finding reported by several attempts is listed once, with the newest attempt; a
// finding already in in.Findings or in.Requests is left out.
func writeEarlierFindings(b *strings.Builder, in ImplementerInput) {
	attempts := slices.Clone(in.EarlierFindings)
	slices.SortStableFunc(attempts, func(a, c AttemptFindings) int { return c.Attempt - a.Attempt })
	seen := slices.Concat(in.Findings, in.Requests)
	wrote := false
	for _, a := range attempts {
		for _, f := range a.Findings {
			if slices.Contains(seen, f) {
				continue
			}
			seen = append(seen, f)
			if !wrote {
				b.WriteString("## Findings from earlier attempts (do not reintroduce these mistakes)\n")
				wrote = true
			}
			fmt.Fprintf(b, "- (attempt %d) %s\n", a.Attempt, f)
		}
	}
	if wrote {
		b.WriteString("Check each change against every caller of a function you change, so a fix does not undo an earlier one.\n\n")
	}
}

// writeSavedPatch writes the section that offers the uncommitted work of an attempt that
// ended without committing.
func writeSavedPatch(b *strings.Builder, sp *SavedPatch) {
	fmt.Fprintf(b, "## Uncommitted work from attempt %d\n", sp.Attempt)
	fmt.Fprintf(b, "Attempt %d ended without committing. mill saved its uncommitted changes and reset the worktree to the branch head.\n\n", sp.Attempt)
	b.WriteString("Files in the saved patch:\n")
	for _, f := range sp.Files {
		fmt.Fprintf(b, "- %s\n", f)
	}
	b.WriteString("\n")
	if sp.Truncated {
		fmt.Fprintf(b, "The patch was cut off at %d KiB. The part kept is below; recreate the rest from the file list above.\n\n", SavedPatchLimit>>10)
	}
	fmt.Fprintf(b, "```diff\n%s\n```\n\n", strings.TrimRight(sp.Content, "\n"))
	b.WriteString("You may reuse this patch (for example with `git apply`) if it still fits the spec, or ignore it.\n\n")
}

// processRules are the rules on processes and scratch files shared by the implementer,
// fixer and resolver prompts.
const processRules = `- Wait only on processes you started yourself (your own background jobs). Never wait on, poll or kill machine-wide process patterns (pgrep, pkill, ps | grep): other agents share this machine.
- Write scratch files under $TMPDIR, never in this directory.
- Reproduce timing problems only with GOMAXPROCS, -race and -count; never start background CPU load (yes, stress tools, busy loops).
- Stop every background process you started before you finish.
`

// writeChecks writes the commands the agent runs before it finishes. With runsCheck it
// lists check_cmd and the task's checks as the gate the agent must pass itself. Without it
// the agent runs the task's checks and the tests of the code it changed (with narrowCheck as
// an example and verifyHint as a further line when set), and is told that mill runs
// check_cmd in the gate, so it must not run it.
func writeChecks(b *strings.Builder, checkCmd string, checks []string, runsCheck bool, narrowCheck, verifyHint string) {
	checkCmd = strings.TrimSpace(checkCmd)
	if runsCheck {
		var cmds []string
		for _, c := range append([]string{checkCmd}, checks...) {
			if strings.TrimSpace(c) != "" {
				cmds = append(cmds, c)
			}
		}
		if len(cmds) > 0 {
			b.WriteString("## Gate (must pass; run these yourself before you finish)\n")
			for _, c := range cmds {
				fmt.Fprintf(b, "- `%s`\n", c)
			}
			b.WriteString("\n")
		}
		return
	}
	b.WriteString("## Run these before you finish\n")
	for _, c := range checks {
		if strings.TrimSpace(c) != "" {
			fmt.Fprintf(b, "- `%s`\n", c)
		}
	}
	b.WriteString("- The tests of the code you changed")
	if n := strings.TrimSpace(narrowCheck); n != "" {
		fmt.Fprintf(b, ", e.g. `%s`", n)
	}
	b.WriteString("\n")
	if h := strings.TrimSpace(verifyHint); h != "" {
		fmt.Fprintf(b, "- %s\n", h)
	}
	b.WriteString("\n")
	if checkCmd != "" {
		b.WriteString("## check_cmd (mill runs it; do not run it yourself)\n")
		fmt.Fprintf(b, "mill runs check_cmd (`%s`) in the gate after you finish and returns its failures to you as findings. Do not run check_cmd yourself.\n\n", checkCmd)
	}
}

// hasCIRequest reports whether a request came from CI, whose failure may need changes to
// files other tasks of the goal own.
func hasCIRequest(requests []Finding) bool {
	return slices.ContainsFunc(requests, func(f Finding) bool { return f.Source == "ci" })
}

// writeRequests writes the requests made after planning, followed by the role's own
// instruction about them.
func writeRequests(b *strings.Builder, requests []Finding, instruction string) {
	b.WriteString("## Requests made after planning (part of this task's scope)\n")
	for _, f := range requests {
		fmt.Fprintf(b, "- %s\n", f)
		if f.Source == "ci" && f.Commit != "" {
			fmt.Fprintf(b, "  CI tested commit %s, which may no longer be the task's head; a later restack may already have resolved it.\n", strx.ShortN(f.Commit, 12))
		}
	}
	b.WriteString("\nThe change must address every one of these requests. Changes needed for them are in scope, even when they go beyond the spec or touch files outside the files the task owns. ")
	b.WriteString(instruction)
	b.WriteString("\n\n")
}

// MaxDiffBytes bounds the diff included in the verifier prompt.
const MaxDiffBytes = 150_000

// VerifierInput is everything the verifier prompt is built from.
type VerifierInput struct {
	Task     taskspec.Spec
	BaseSHA  string
	Diff     string
	DiffStat string
	Gate     gate.Result
	// OutsideOwns lists changed files that no pattern in the task's owns matches.
	OutsideOwns []string
	// Flaky lists gate commands that failed once and passed on a re-run.
	Flaky []string
	// Siblings are the other tasks of the task's goal; empty for a standalone task.
	Siblings []SiblingTask
	// BaseChanged lists files that changed on the base branch since the task started.
	BaseChanged []string
	// BaseChangedStat is the diffstat of those base changes, shown with BaseChanged.
	BaseChangedStat string
	// Requests are the operator, merge-check and ci findings recorded after planning,
	// oldest first. They are part of the task's scope.
	Requests []Finding
	// ScopeFiles are files recorded as part of the task's scope; the task may change them
	// like the files it owns.
	ScopeFiles []string
}

// SiblingTask is another task of the same goal, shown to the verifier and the implementer so
// they can tell which work belongs elsewhere.
type SiblingTask struct {
	ID      string
	Title   string
	Owns    []string
	Summary string
}

// Verifier builds the verifier prompt.
func Verifier(in VerifierInput) string {
	var b strings.Builder
	t := in.Task
	b.WriteString("You are an independent reviewer. Decide whether the change below fully implements the task. You did not write it.\n\n")
	fmt.Fprintf(&b, "# Task %s: %s\n\nKind: %s\n\n## Spec\n%s\n\n", t.ID, t.Title, t.Kind, strings.TrimSpace(t.Spec))
	if len(t.Acceptance) > 0 {
		b.WriteString("## Acceptance criteria (check every one)\n")
		for i, a := range t.Acceptance {
			fmt.Fprintf(&b, "%d. %s\n", i+1, a)
		}
		b.WriteString("\n")
	}
	if len(in.ScopeFiles) > 0 {
		b.WriteString("## Files the task may change besides the files it owns\n")
		for _, f := range in.ScopeFiles {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		b.WriteString("\nThese files were added to the task's scope. Changes to them are in scope: do not call them out of scope.\n\n")
	}
	if len(in.Requests) > 0 {
		writeRequests(&b, in.Requests, "Fail the verdict with a finding for any request that is not addressed. Changes and tests that address these requests are in scope, including tests in files outside the files the task owns: do not call them out of scope.")
	}
	if len(in.Siblings) > 0 {
		b.WriteString("## Other tasks of this goal\n")
		for _, s := range in.Siblings {
			owns := "(none)"
			if len(s.Owns) > 0 {
				owns = strings.Join(s.Owns, ", ")
			}
			fmt.Fprintf(&b, "- %s: %s\n  Owns: %s\n  Summary: %s\n", s.ID, s.Title, owns, s.Summary)
		}
		b.WriteString("\nThese tasks are done separately. Work that belongs to another task's scope is out of scope here: do not fail this task for findings about it.\n\n")
	}
	b.WriteString("## Gate results (already run by mill on this exact change)\n")
	if len(in.Gate.Commands) == 0 {
		fmt.Fprintf(&b, "No commands ran: %s\n", in.Gate.Reason)
	}
	for _, c := range in.Gate.Commands {
		status := "passed"
		if !c.Passed() {
			status = "FAILED"
		}
		fmt.Fprintf(&b, "- `%s`: %s\n", c.Cmd, status)
	}
	b.WriteString("\n")
	if len(in.Flaky) > 0 {
		b.WriteString("## Flaky gate commands\n")
		for _, c := range in.Flaky {
			fmt.Fprintf(&b, "- `%s`\n", c)
		}
		b.WriteString("\nThese commands failed once and passed on a re-run. Fail with a finding if the change itself could make them nondeterministic (for example new tests that depend on timing, ordering, shared state or the environment).\n\n")
	}
	fmt.Fprintf(&b, "## Change (diff from %s to HEAD)\n", strx.ShortN(in.BaseSHA, 12))
	if len(in.Diff) > MaxDiffBytes {
		fmt.Fprintf(&b, "The diff is too large to include (%d bytes). Files changed:\n```\n%s\n```\nRead the changed files to review them.\n\n", len(in.Diff), in.DiffStat)
	} else {
		fmt.Fprintf(&b, "```diff\n%s\n```\n\n", in.Diff)
	}
	if len(in.BaseChanged) > 0 {
		b.WriteString("## Changed on the base since this task started\n")
		for _, f := range in.BaseChanged {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		fmt.Fprintf(&b, "\n```\n%s\n```\n", strings.TrimRight(in.BaseChangedStat, "\n"))
		b.WriteString("\nCheck that this task's change does not duplicate or contradict what landed on the base in these files (for example a second section with the same purpose). Report a finding if it does.\n\n")
	}
	if len(in.OutsideOwns) > 0 {
		b.WriteString("## Files changed outside the files the task owns\n")
		for _, f := range in.OutsideOwns {
			fmt.Fprintf(&b, "- %s\n", f)
		}
		required := "the spec or the acceptance criteria require each of them"
		if len(in.Requests) > 0 {
			required = "the spec, the acceptance criteria or a request made after planning require each of them (files named in a request are allowed)"
		}
		fmt.Fprintf(&b, "\nThese files are outside the files the task owns. Pass only if %s; otherwise fail with a finding naming the file. A change outside the owned files that nothing requires is a blocking finding.\n\n", required)
		fmt.Fprintf(&b, "The one exception is a change the gate needs: the task's checks or check_cmd fail without it, as the commit messages from `git log %s..HEAD` explain. Such a change is not a reason to fail: when the file's only problem is that it is outside the files the task owns, either pass, or report it with gate_required true and blocking false. Report any other problem in that file as usual, with gate_required false.\n\n", strx.ShortN(in.BaseSHA, 12))
	}
	unmet := "an acceptance criterion is not met"
	if len(in.Requests) > 0 {
		unmet = "an acceptance criterion or a request made after planning is not met"
	}
	b.WriteString(`## How to review
- You may read any file in this directory for context. Do not modify anything.
- Check each acceptance criterion against the code and the tests. A criterion without a test that proves it is not met.
- Look for bugs, missing edge cases, and changes outside the task's scope.
- Mark each finding blocking true or false. It is true only when ` + unmet + `, or the change has a bug. Style, naming, refactoring ideas, extra tests and similar suggestions are blocking false.
- verdict "pass" only if every criterion is met and you found no blocking problem.
- verdict "fail" only with at least one blocking finding. Non-blocking findings are recorded as follow-ups of the goal and do not cost an attempt; report them with either verdict.
- Each finding names a file, a line (0 if the problem is a missing file or not tied to a line) and a concrete issue the implementer can fix.
- Give your answer as the structured output: verdict, summary, findings.
`)
	return b.String()
}
