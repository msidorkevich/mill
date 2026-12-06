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
)

// signature describes how one failed attempt failed. Tests are the sorted failing tests of a
// gate failure, or its failing commands when no tests are known; Files are the sorted refused
// files of an owns refusal, or the files of a gate failure's failing tests.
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

// signatureEqual reports whether two attempts failed the same way.
func signatureEqual(a, b signature) bool {
	return a.Kind == b.Kind && slices.Equal(a.Tests, b.Tests) && slices.Equal(a.Files, b.Files)
}

// summary describes how the attempt failed, for a block reason.
func (s signature) summary() string {
	if s.Kind == signatureOwns {
		return "changed " + strings.Join(s.Files, ", ") + " outside owns"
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

// loopFailed records sig, the signature of a failed attempt, and checks the task's signatures
// across all runs: when the last two are equal, or alternate between an owns refusal on a file
// and a gate failure in its tests, it records a task-loop event and returns the block reason.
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
	var kind, reason string
	if signatureEqual(prev, last) {
		kind = "repeat"
		reason = fmt.Sprintf("the last two attempts failed the same way (%s); fix the cause instead of retrying: widen owns with `mill task edit %s`, or order the tasks / wait for the sibling that owns the tests",
			last.summary(), taskID)
	} else if f, ok := signatureAlternate(prev, last); ok {
		kind = "alternate"
		reason = fmt.Sprintf("attempts alternate between changing %s outside owns and failing its tests; widen owns with `mill task edit %s` to include %s and its tests, or make the task depend on the owner",
			f, taskID, f)
	} else {
		return "", nil
	}
	if _, err := p.Store.AppendEvent(ctx, LoopEvent, "", taskID, map[string]any{
		"attempt": last.Attempt, "kind": kind, "signatures": []signature{prev, last}, "reason": reason,
	}); err != nil {
		return "", fmt.Errorf("record the loop of %s: %w", taskID, err)
	}
	p.logf("%s a%d loop      %s", taskID, last.Attempt, reason)
	return reason, nil
}
