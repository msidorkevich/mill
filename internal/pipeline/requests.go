package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"

	"github.com/msidorkevich/mill/internal/prompt"
	"github.com/msidorkevich/mill/internal/store"
)

// requestSources are the finding sources that ask for work after planning: they widen the
// task's scope rather than report a defect of one attempt.
var requestSources = []string{"operator", "merge-check", "ci"}

// ciSupersedingEvents are the task events after which the task's head is no longer the
// commit an earlier CI run tested, so the ci requests recorded before them are retired.
var ciSupersedingEvents = []string{RestackedDependentEvent, "task-rebased", "task-published"}

// ScopeRequests returns the requests made for a task since its last task-landed event (all
// of its events when it never landed): the operator, merge-check and ci findings, oldest
// first, followed by the verifier findings of the most recent failed verdict, with exact
// duplicates collapsed. A later failed verdict replaces the verifier findings of an earlier
// one and a later passing verdict clears them; findings the verdict left to other tasks (its
// verifier-out-of-scope event) are not requests of this task. A ci request recorded before a
// later task-restacked, task-rebased or task-published event of the task is dropped: CI
// tested a commit the task has since moved on from.
func ScopeRequests(ctx context.Context, s *store.Store, taskID string) ([]prompt.Finding, error) {
	evs, err := s.TaskEvents(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the events of task %s to collect its requests: %w", taskID, err)
	}
	start := 0
	for i := len(evs) - 1; i >= 0; i-- {
		if evs[i].Kind == "task-landed" {
			start = i + 1
			break
		}
	}
	var out, verifier []prompt.Finding
	verdictAttempt := 0
	for _, ev := range evs[start:] {
		if slices.Contains(ciSupersedingEvents, ev.Kind) {
			out = slices.DeleteFunc(out, func(f prompt.Finding) bool { return f.Source == "ci" })
			continue
		}
		switch ev.Kind {
		case "attempt-findings":
			var d struct {
				Findings []prompt.Finding `json:"findings"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return nil, fmt.Errorf("read the findings of task %s in event %d: %w", taskID, ev.Seq, err)
			}
			for _, f := range d.Findings {
				if slices.Contains(requestSources, f.Source) && !slices.Contains(out, f) {
					out = append(out, f)
				}
			}
		case "task-verdict":
			var d struct {
				Attempt int                   `json:"attempt"`
				Verdict prompt.VerifierOutput `json:"verdict"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return nil, fmt.Errorf("read the verdict of task %s in event %d: %w", taskID, ev.Seq, err)
			}
			verifier, verdictAttempt = nil, d.Attempt
			if d.Verdict.Verdict == "pass" {
				continue
			}
			for _, f := range d.Verdict.Findings {
				if f.Source == "verifier" {
					verifier = append(verifier, f)
				}
			}
		case "verifier-out-of-scope":
			var d struct {
				Attempt  int              `json:"attempt"`
				Findings []prompt.Finding `json:"findings"`
			}
			if err := json.Unmarshal(ev.Data, &d); err != nil {
				return nil, fmt.Errorf("read the out-of-scope findings of task %s in event %d: %w", taskID, ev.Seq, err)
			}
			if d.Attempt != verdictAttempt {
				continue
			}
			verifier = slices.DeleteFunc(verifier, func(f prompt.Finding) bool { return slices.Contains(d.Findings, f) })
		}
	}
	for _, f := range verifier {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out, nil
}
