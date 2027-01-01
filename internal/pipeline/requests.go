package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"time"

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
// verifier-out-of-scope event) are not requests of this task, and neither are its
// non-blocking findings. A ci request recorded before a
// later task-restacked, task-rebased or task-published event of the task is dropped: CI
// tested a commit the task has since moved on from.
//
// An operator or merge-check request counts as addressed, and is no longer returned, once a
// task-verdict that passed is recorded for an attempt that started after the request was
// recorded: that attempt ran with the request in its prompt. The attempt's start is the
// earliest start of an attempt of the task with the verdict's attempt number. A request
// recorded after that start (during the attempt, or later) is not addressed by the verdict;
// when the start cannot be found nothing is marked addressed. A passing verdict does not
// retire ci requests. The events themselves are never changed.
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
	attempts, err := s.Attempts(ctx, taskID)
	if err != nil {
		return nil, fmt.Errorf("read the attempts of task %s to collect its requests: %w", taskID, err)
	}
	attemptStart := map[int]time.Time{}
	for _, a := range attempts {
		if first, ok := attemptStart[a.N]; !ok || a.StartedAt.Before(first) {
			attemptStart[a.N] = a.StartedAt
		}
	}
	type request struct {
		f  prompt.Finding
		at time.Time
	}
	var reqs []request
	var verifier []prompt.Finding
	verdictAttempt := 0
	for _, ev := range evs[start:] {
		if slices.Contains(ciSupersedingEvents, ev.Kind) {
			reqs = slices.DeleteFunc(reqs, func(r request) bool { return r.f.Source == "ci" })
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
				if !slices.Contains(requestSources, f.Source) {
					continue
				}
				if i := slices.IndexFunc(reqs, func(r request) bool { return r.f == f }); i >= 0 {
					reqs[i].at = ev.At
				} else {
					reqs = append(reqs, request{f, ev.At})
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
				if began, ok := attemptStart[d.Attempt]; ok {
					reqs = slices.DeleteFunc(reqs, func(r request) bool { return r.f.Source != "ci" && r.at.Before(began) })
				}
				continue
			}
			for _, f := range d.Verdict.Findings {
				if f.Source == "verifier" && !f.NonBlocking {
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
	var out []prompt.Finding
	for _, r := range reqs {
		out = append(out, r.f)
	}
	for _, f := range verifier {
		if !slices.Contains(out, f) {
			out = append(out, f)
		}
	}
	return out, nil
}
