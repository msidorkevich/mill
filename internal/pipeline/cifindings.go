package pipeline

import (
	"context"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/prompt"
)

// CICheck is one check of a CI run as the status hook reports it. It has the fields of
// hook.StatusCheck, which converts to it (pipeline cannot import hook: hook imports pipeline).
type CICheck struct {
	Name    string
	State   string
	URL     string
	Summary string
	Log     string
}

// RecordCIFailure records the failing checks of a CI run (as reported by the status hook) as
// the findings of a new attempt number, so the next Run starts its implementer with them.
// Checks whose state is not failure are left out; with no failing check it fails. Every
// finding names commit, the commit CI tested.
func (p *Pipeline) RecordCIFailure(ctx context.Context, taskID, commit string, checks []CICheck) error {
	findings := CIFindings(commit, checks)
	if len(findings) == 0 {
		return fmt.Errorf("CI result for %s has no failing check to record", taskID)
	}
	prev, err := p.Store.MaxAttemptN(ctx, taskID)
	if err != nil {
		return err
	}
	return p.recordFindings(ctx, taskID, prev+1, findings)
}

// CIFindings returns one finding per failing check (state failure) of a CI run, in the order
// of checks, each naming commit, the commit CI tested. Checks that did not fail are left out;
// with no failing check it returns an empty list. It writes nothing.
func CIFindings(commit string, checks []CICheck) []prompt.Finding {
	var findings []prompt.Finding
	for _, c := range checks {
		if c.State == "failure" {
			f := ciFinding(c)
			f.Commit = commit
			findings = append(findings, f)
		}
	}
	return findings
}

// ciFinding describes one failing CI check.
func ciFinding(c CICheck) prompt.Finding {
	issue := fmt.Sprintf("CI check `%s` failed", c.Name)
	if c.URL != "" {
		issue += " (" + c.URL + ")"
	}
	if s := strings.TrimSpace(c.Summary); s != "" {
		issue += ". Summary:\n" + indent(s)
	}
	if l := strings.TrimRight(c.Log, "\n"); strings.TrimSpace(l) != "" {
		issue += "\nFailing log lines:\n" + indent(l)
	} else {
		issue += "\nThe status hook reported no log lines"
		if c.URL != "" {
			issue += "; read the job log at " + c.URL
		}
		issue += "."
	}
	return prompt.Finding{Source: "ci", Issue: issue}
}
