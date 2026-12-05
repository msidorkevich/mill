package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
)

// ReviewHeads is what the store recorded about the review branch of one task: every sha it
// was published at and the sha it is published at now.
type ReviewHeads struct {
	TaskID string
	Status string
	// PublishedSHA is the sha the branch row records as published now; "" if none.
	PublishedSHA string
	// SHAs are every sha recorded for the task's review branch: its PublishedSHA and the sha
	// of each of its task-published events (publishes and republishes), without duplicates.
	SHAs []string
}

// GoalReviewHeads returns the recorded review branch heads of every task of goalID that has
// any, in plan order.
func (s *Store) GoalReviewHeads(ctx context.Context, goalID string) ([]ReviewHeads, error) {
	tasks, err := s.GoalTasks(ctx, goalID)
	if err != nil {
		return nil, fmt.Errorf("read the tasks of goal %s: %w", goalID, err)
	}
	var out []ReviewHeads
	for _, t := range tasks {
		h := ReviewHeads{TaskID: t.ID, Status: t.Status}
		seen := map[string]bool{}
		add := func(sha string) {
			if sha != "" && !seen[sha] {
				seen[sha] = true
				h.SHAs = append(h.SHAs, sha)
			}
		}
		b, err := s.GetBranch(ctx, t.ID)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return nil, fmt.Errorf("read the branch of %s: %w", t.ID, err)
		}
		h.PublishedSHA = b.PublishedSHA
		add(b.PublishedSHA)
		evs, err := s.TaskEvents(ctx, t.ID)
		if err != nil {
			return nil, fmt.Errorf("read the events of %s: %w", t.ID, err)
		}
		for _, e := range evs {
			if e.Kind != "task-published" {
				continue
			}
			var d struct {
				SHA string `json:"sha"`
			}
			if err := json.Unmarshal(e.Data, &d); err != nil {
				return nil, fmt.Errorf("corrupt task-published event %d of %s: %w", e.Seq, t.ID, err)
			}
			add(d.SHA)
		}
		if len(h.SHAs) > 0 {
			out = append(out, h)
		}
	}
	return out, nil
}
