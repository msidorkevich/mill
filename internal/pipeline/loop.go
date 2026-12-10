package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/gate"
)

// Event kinds of loop detection.
const (
	// SignatureEvent records how a failed attempt failed: its kind and failing tests or files.
	SignatureEvent = "attempt-signature"
	// LoopEvent records that a task was blocked because its attempts repeat or alternate.
	LoopEvent = "task-loop"
)

// Signature kinds.
const (
	signatureGate = "gate" // a gate failure that triage did not clear
	signatureOwns = "owns" // an owns refusal
	// signatureLeftover is a refusal of files with conflict markers or left by a tool.
	signatureLeftover = "leftover"
)

// signature describes how one failed attempt failed. Tests are the sorted failing tests of a
// gate failure, or its failing commands when no tests are known; Files are the sorted refused
// files of an owns or leftover refusal, or the files of a gate failure's failing tests.
type signature struct {
	Attempt int      `json:"attempt"`
	Kind    string   `json:"kind"`
	Tests   []string `json:"tests"`
	Files   []string `json:"files"`
}

// gateSignature is the signature of attempt n whose triaged gate tr still fails in dir.
func gateSignature(ctx context.Context, dir string, n int, tr triageResult) signature {
	s := signature{Attempt: n, Kind: signatureGate, Tests: []string{}, Files: []string{}}
	for i, c := range tr.gate.Commands {
		if c.Passed() || c.Skipped {
			continue
		}
		names, found := tr.realTests[i]
		if !found {
			var err error
			names, found, err = gate.FailedTests(c)
			if err != nil {
				found = false
			}
		}
		if !found || len(names) == 0 {
			s.Tests = append(s.Tests, c.Cmd)
			continue
		}
		s.Tests = append(s.Tests, names...)
		if where, ok := testFiles(ctx, dir, c, names); ok {
			for _, name := range names {
				s.Files = append(s.Files, where[name])
			}
		}
	}
	slices.Sort(s.Tests)
	s.Tests = slices.Compact(s.Tests)
	slices.Sort(s.Files)
	s.Files = slices.Compact(s.Files)
	return s
}

// ownsSignature is the signature of attempt n refused for changing files outside owns.
func ownsSignature(n int, refused []string) signature {
	files := slices.Clone(refused)
	slices.Sort(files)
	return signature{Attempt: n, Kind: signatureOwns, Tests: []string{}, Files: slices.Compact(files)}
}

// leftoverSignature is the signature of attempt n refused for committing leftover files.
func leftoverSignature(n int, files []string) signature {
	s := ownsSignature(n, files)
	s.Kind = signatureLeftover
	return s
}

// signatureEqual reports whether two attempts failed the same way.
func signatureEqual(a, b signature) bool {
	return a.Kind == b.Kind && slices.Equal(a.Tests, b.Tests) && slices.Equal(a.Files, b.Files)
}

// summary describes how the attempt failed, for a block reason.
func (s signature) summary() string {
	if s.Kind == signatureOwns {
		return "changed " + strings.Join(s.Files, ", ") + " outside owns"
	}
	if s.Kind == signatureLeftover {
		return "committed " + strings.Join(s.Files, ", ") + " with conflict markers or as leftover backup files"
	}
	return "gate failing " + strings.Join(s.Tests, ", ")
}

// signatureAlternate returns the refused file F when one of a and b is an owns refusal on F
// and the other a gate failure whose failing tests all live in F's test file.
func signatureAlternate(a, b signature) (string, bool) {
	owns, g := a, b
	if a.Kind == signatureGate {
		owns, g = b, a
	}
	if owns.Kind != signatureOwns || g.Kind != signatureGate || len(g.Files) == 0 {
		return "", false
	}
	for _, f := range owns.Files {
		all := true
		for _, tf := range g.Files {
			if !testFileOf(f, tf) {
				all = false
				break
			}
		}
		if all {
			return f, true
		}
	}
	return "", false
}

// testFileOf reports whether test is a test file of f: a Go test file in f's package directory,
// or a file whose class base name is f's with a Test/Tests/IT suffix or a Test prefix.
func testFileOf(f, test string) bool {
	if strings.HasSuffix(test, "_test.go") {
		return path.Ext(f) == ".go" && path.Dir(f) == path.Dir(test)
	}
	base := strings.TrimSuffix(path.Base(f), path.Ext(f))
	tb := strings.TrimSuffix(path.Base(test), path.Ext(test))
	if base == "" || tb == base {
		return false
	}
	for _, sfx := range []string{"Tests", "Test", "IT"} {
		if strings.TrimSuffix(tb, sfx) == base {
			return true
		}
	}
	return strings.TrimPrefix(tb, "Test") == base
}

// signatures returns the task's attempt signatures across all its runs, oldest first.
func (p *Pipeline) signatures(ctx context.Context, taskID string) ([]signature, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the attempt signatures of %s: %w", taskID, err)
	}
	var out []signature
	for _, ev := range evs {
		if ev.Kind != SignatureEvent {
			continue
		}
		var s signature
		if err := json.Unmarshal(ev.Data, &s); err != nil {
			return nil, fmt.Errorf("read attempt signature event %d of %s: %w", ev.Seq, taskID, err)
		}
		out = append(out, s)
	}
	return out, nil
}

// signatureRepeats returns the owns refusal and the gate failure when the last three
// signatures are A, B, A with one of A and B an owns refusal and the other a gate failure. A
// repeated pair A, B, A, B ends in such a triple too. The gate's tests need not be related to
// the refused files: failing the same way again shows that retrying does not help.
func signatureRepeats(sigs []signature) (owns, g signature, ok bool) {
	if len(sigs) < 3 {
		return signature{}, signature{}, false
	}
	first, mid, last := sigs[len(sigs)-3], sigs[len(sigs)-2], sigs[len(sigs)-1]
	if !signatureEqual(first, last) {
		return signature{}, signature{}, false
	}
	owns, g = last, mid
	if last.Kind == signatureGate {
		owns, g = mid, last
	}
	return owns, g, owns.Kind == signatureOwns && g.Kind == signatureGate
}

// loopReason is the block reason of every loop: what repeats, then both ways out of it.
// refused are the files of the loop's owns refusal, if it has one, and owners the tasks known
// to own them.
func loopReason(what, taskID string, refused, owners []string) string {
	files := "the files the fix needs"
	if len(refused) > 0 {
		files = strings.Join(refused, ", ")
	}
	owner := "the task that owns them"
	if len(owners) > 0 {
		owner = "their owner " + strings.Join(owners, ", ")
	}
	return fmt.Sprintf("%s; fix the cause instead of retrying: widen owns with `mill task edit %s` to include %s, or order the tasks by making %s depend on %s",
		what, taskID, files, taskID, owner)
}

// refusedOwners returns the sorted tasks that own any of files, as recorded by the latest
// owns-outside event of taskID naming each file.
func (p *Pipeline) refusedOwners(ctx context.Context, taskID string, files []string) ([]string, error) {
	evs, err := p.Store.TaskEvents(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the owners of the files %s was refused: %w", taskID, err)
	}
	latest := map[string][]string{}
	for _, ev := range evs {
		if ev.Kind != "owns-outside" {
			continue
		}
		var d struct {
			Files  []string            `json:"files"`
			Owners map[string][]string `json:"owners"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return nil, fmt.Errorf("read owns-outside event %d of %s: %w", ev.Seq, taskID, err)
		}
		for _, f := range d.Files {
			latest[f] = d.Owners[f]
		}
	}
	var out []string
	for _, f := range files {
		out = append(out, latest[f]...)
	}
	slices.Sort(out)
	return slices.Compact(out), nil
}

// loopFailed records sig, the signature of a failed attempt, and checks the task's signatures
// across all runs: when the last two are equal, or alternate between an owns refusal on a file
// and a gate failure in its tests, or an owns refusal and any gate failure alternate and one of
// them comes back, it records a task-loop event and returns the block reason.
func (p *Pipeline) loopFailed(ctx context.Context, taskID string, sig signature) (string, error) {
	if _, err := p.Store.AppendEvent(ctx, SignatureEvent, "", taskID, sig); err != nil {
		return "", fmt.Errorf("record the signature of attempt %d: %w", sig.Attempt, err)
	}
	sigs, err := p.signatures(ctx, taskID)
	if err != nil {
		return "", err
	}
	if len(sigs) < 2 {
		return "", nil
	}
	prev, last := sigs[len(sigs)-2], sigs[len(sigs)-1]
	var kind, what string
	var refused []string
	looped := []signature{prev, last}
	if signatureEqual(prev, last) {
		kind = "repeat"
		what = fmt.Sprintf("the last two attempts failed the same way (%s)", last.summary())
		if last.Kind == signatureOwns {
			refused = last.Files
		}
	} else if f, ok := signatureAlternate(prev, last); ok {
		kind = "alternate"
		what = fmt.Sprintf("attempts alternate between changing %s outside owns and failing its tests", f)
		refused = prev.Files
		if last.Kind == signatureOwns {
			refused = last.Files
		}
	} else if owns, g, ok := signatureRepeats(sigs); ok {
		kind = "alternate"
		what = fmt.Sprintf("attempts alternate between changing %s outside owns and failing %s",
			strings.Join(owns.Files, ", "), strings.Join(g.Tests, ", "))
		refused = owns.Files
		looped = sigs[len(sigs)-3:]
	} else {
		return "", nil
	}
	owners, err := p.refusedOwners(ctx, taskID, refused)
	if err != nil {
		return "", err
	}
	reason := loopReason(what, taskID, refused, owners)
	if last.Kind == signatureLeftover {
		// Widening owns does not help: the files themselves must go or be fixed.
		reason = fmt.Sprintf("%s; resolve the conflict markers or delete the files, or, for a backup-like file that is meant, name its exact path in the task with `mill task edit %s`", what, taskID)
	}
	if _, err := p.Store.AppendEvent(ctx, LoopEvent, "", taskID, map[string]any{
		"attempt": last.Attempt, "kind": kind, "signatures": looped, "reason": reason,
	}); err != nil {
		return "", fmt.Errorf("record the loop of %s: %w", taskID, err)
	}
	p.logf("%s a%d loop      %s", taskID, last.Attempt, reason)
	return reason, nil
}
