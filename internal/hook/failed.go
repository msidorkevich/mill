package hook

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/msidorkevich/mill/internal/store"
)

// maxFailureLine caps the output line quoted in a publish failure reason.
const maxFailureLine = 80

// PublishFailure reports whether the latest publish hook run in evs (a task's events in seq
// order) failed: it exited non-zero or timed out, and no later successful publish or update
// run recorded a PR URL. reason is "exit N: <last output line>" or "timed out". failed is
// false when no publish hook ran.
func PublishFailure(evs []store.Event) (reason string, failed bool, err error) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != RunEvent {
			continue
		}
		var d struct {
			Event      string `json:"event"`
			ExitCode   int    `json:"exit_code"`
			TimedOut   bool   `json:"timed_out"`
			OutputTail string `json:"output_tail"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", false, fmt.Errorf("corrupt %s event %d: %w", RunEvent, evs[i].Seq, err)
		}
		if d.Event != EventPublish {
			continue
		}
		if d.ExitCode == 0 && !d.TimedOut {
			return "", false, nil
		}
		url, err := laterRunPRURL(evs[i+1:])
		if err != nil {
			return "", false, err
		}
		if url != "" {
			return "", false, nil
		}
		if d.TimedOut {
			return "timed out", true, nil
		}
		reason = fmt.Sprintf("exit %d", d.ExitCode)
		if line := lastLine(d.OutputTail); line != "" {
			reason += ": " + line
		}
		return reason, true, nil
	}
	return "", false, nil
}

// lastLine is the last non-blank line of out, trimmed and cut to maxFailureLine runes.
func lastLine(out string) string {
	lines := strings.Split(strings.TrimSpace(out), "\n")
	line := strings.TrimSpace(lines[len(lines)-1])
	if r := []rune(line); len(r) > maxFailureLine {
		line = string(r[:maxFailureLine-1]) + "…"
	}
	return line
}

// laterRunPRURL is the PR URL in the output of the newest successful publish or update hook
// run in evs that printed one; "" when none did. Only PublishFailure scans events for it:
// everything else reads the branch's pr_url.
func laterRunPRURL(evs []store.Event) (string, error) {
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind != RunEvent {
			continue
		}
		var d struct {
			Event      string `json:"event"`
			ExitCode   int    `json:"exit_code"`
			TimedOut   bool   `json:"timed_out"`
			OutputTail string `json:"output_tail"`
		}
		if err := json.Unmarshal(evs[i].Data, &d); err != nil {
			return "", fmt.Errorf("corrupt %s event %d: %w", RunEvent, evs[i].Seq, err)
		}
		if (d.Event != EventPublish && d.Event != EventUpdate) || d.ExitCode != 0 || d.TimedOut {
			continue
		}
		if u := PRURL(d.OutputTail); u != "" {
			return u, nil
		}
	}
	return "", nil
}
