package store

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
)

// GreenCombinedCovers reports whether the newest combined-checked event whose heads include
// every task in heads covers them green: it recorded those heads for those tasks, ran on base,
// and either is green or, when red, holds a green probe whose branches include every task in
// heads (the red came from a task outside them). The caller passes the current base tip; an
// event's base equal to it counts. Only the result "green" counts as green. Events recorded
// without heads cover nothing. No tasks, or no covering event, is false. An event whose data
// or probes cannot be read is an error naming its seq.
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
			Probes json.RawMessage   `json:"probes"`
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
		if d.Base != base {
			return false, nil
		}
		for id, h := range heads {
			if d.Heads[id] != h {
				return false, nil
			}
		}
		switch d.Result {
		case "green":
			return true, nil
		case "red":
			return greenProbeCovers(ev.Seq, d.Probes, heads)
		}
		return false, nil
	}
	return false, nil
}

// greenProbeCovers reports whether one of the probes of combined-checked event seq is green
// and merged every task in heads.
func greenProbeCovers(seq int64, raw json.RawMessage, heads map[string]string) (bool, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return false, nil
	}
	var probes []struct {
		Branches []string `json:"branches"`
		Result   string   `json:"result"`
		Note     string   `json:"note"`
	}
	if err := json.Unmarshal(raw, &probes); err != nil {
		return false, fmt.Errorf("the probes of combined-checked event %d are unreadable: %w; check the mill database", seq, err)
	}
	for _, p := range probes {
		if p.Result != "green" {
			continue
		}
		all := true
		for id := range heads {
			if !slices.Contains(p.Branches, id) {
				all = false
				break
			}
		}
		if all {
			return true, nil
		}
	}
	return false, nil
}
