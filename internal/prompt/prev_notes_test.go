package prompt

import (
	"strings"
	"testing"
)

const (
	prevNotesHeading  = "## Where the previous attempt got to"
	investigationRule = "first state the cause you found and the fix you plan"
	continueFromNotes = "Continue from there instead of starting over."
)

func TestPrevNotesSectionOnlyWhenPresent(t *testing.T) {
	t.Parallel()
	p := Implementer(ImplementerInput{Task: task, Attempt: 2, MaxAttempts: 3, PreviousNotes: "The cause is in parser.go."})
	assertOrder(t, p, prevNotesHeading, "The cause is in parser.go.", continueFromNotes, "## Rules")

	for _, notes := range []string{"", " \n"} {
		p = Implementer(ImplementerInput{Task: task, Attempt: 2, MaxAttempts: 3, PreviousNotes: notes})
		if strings.Contains(p, prevNotesHeading) || strings.Contains(p, continueFromNotes) {
			t.Errorf("notes %q: prompt has the previous attempt section", notes)
		}
	}
}

func TestImplementerAlwaysAsksForCauseBeforeLongExperiments(t *testing.T) {
	t.Parallel()
	for _, in := range []ImplementerInput{
		{Task: task, Attempt: 1, MaxAttempts: 3},
		{Task: task, Attempt: 2, MaxAttempts: 3, PreviousNotes: "notes"},
	} {
		if p := Implementer(in); !strings.Contains(p, investigationRule) {
			t.Errorf("attempt %d: prompt missing the investigation instruction", in.Attempt)
		}
	}
}
