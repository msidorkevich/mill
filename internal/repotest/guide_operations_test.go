package repotest

import (
	"fmt"
	"strings"
	"testing"
)

// guideOperationsProblems reports each phrase that the GUIDE text lacks. Each phrase is a line
// of the operator documentation that a reader depends on: the retry of push refusals, the host
// hold and the signal stop, the interrupted-run item, the systemd unit and the no-runner CI re-run.
func guideOperationsProblems(body string) []string {
	var problems []string
	for _, want := range []string{
		// Push refusals: retryable ones are retried, permanent ones block at once, and a retry republishes.
		"(<reason>); retrying in <wait> (try <n> of 4)",
		"waiting 5 s, 10 s\nand 20 s before the second, third and fourth",
		"blocked at once, with no further push",
		"push refused by the forge after <n> tries: <reason>",
		"Retrying it publishes that same head again, without a new attempt",
		// Host hold: keeper and sync host failures hold or do not block; the signal stop line.
		"No user exists for\nuid 501",
		"run stopped by SIGTERM; interrupted attempts start again on the next run, uncounted",
		// Interrupted-run needs item and its command.
		"run of <goal> was interrupted at <time UTC> (pid <pid>)",
		// Keep mill run running: the unit, the commands and the doctor check.
		"## Keep mill run running",
		"ExecStart=/home/you/.local/bin/mill run",
		"WorkingDirectory=/home/you/src/myrepo",
		"Restart=on-failure",
		"RestartSec=30",
		"WantedBy=default.target",
		"systemctl --user daemon-reload",
		"systemctl --user enable --now mill-run.service",
		"loginctl enable-linger $USER",
		"`mill doctor` has a `supervisor` check",
		// No-runner CI re-run and its limit.
		"CI jobs cancelled before a runner started",
		"up to 3\ntimes per head",
		"the CI fixer does not start",
	} {
		if !strings.Contains(body, want) {
			problems = append(problems, fmt.Sprintf("docs/GUIDE.md lacks %q", want))
		}
	}
	return problems
}

func TestGuideDocumentsPushRetryHostHoldInterruptedRunsAndSupervisor(t *testing.T) {
	for _, p := range guideOperationsProblems(string(repoFile(t, "docs/GUIDE.md"))) {
		t.Error(p)
	}
}

func TestGuideOperationsMissingPhraseIsReported(t *testing.T) {
	got := guideOperationsProblems("## Keep mill run running\n")
	var missing bool
	for _, p := range got {
		if p == "docs/GUIDE.md lacks \"Restart=on-failure\"" {
			missing = true
		}
	}
	if !missing || len(got) == 0 {
		t.Errorf("problems %q do not name the missing Restart=on-failure line", got)
	}
}
