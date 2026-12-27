package store

import (
	"context"
	"encoding/json"
	"fmt"
)

// GreenCombinedCovers reports whether the newest combined-checked event whose heads include
// every task in heads is green, recorded those heads for those tasks, and ran on base. The
// caller passes the current base tip; an event's base equal to it counts. Events recorded
// without heads cover nothing. No tasks, or no covering event, is false.
func (s *Store) GreenCombinedCovers(ctx context.Context, heads map[string]string, base string) (bool, error) {
	if len(heads) == 0 {
		return false, nil
	}
	evs, err := s.queryEvents(ctx, `SELECT seq, at, kind, COALESCE(goal_id, ''), COALESCE(task_id, ''), data
		FROM events WHERE kind = 'combined-checked' ORDER BY seq DESC`)
	if err != nil {
		return false, fmt.Errorf("read the combined-checked events: %w", err)
	}
	for _, ev := range evs {
		var d struct {
			Base   string            `json:"base"`
			Result string            `json:"result"`
			Heads  map[string]string `json:"heads"`
		}
		if err := json.Unmarshal(ev.Data, &d); err != nil {
			return false, fmt.Errorf("combined-checked event %d is unreadable: %w", ev.Seq, err)
		}
		covers := true
		for id := range heads {
			if _, ok := d.Heads[id]; !ok {
				covers = false
				break
			}
		}
		if !covers {
			continue
		}
		if d.Result != "green" || d.Base != base {
			return false, nil
		}
		for id, h := range heads {
			if d.Heads[id] != h {
				return false, nil
			}
		}
		return true, nil
	}
	return false, nil
}
