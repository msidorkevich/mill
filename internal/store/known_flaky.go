package store

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
)

// KnownFlakyTests returns the names that the store's repository has a record of as flaky,
// compared by top-level test name (a subtest counts as its test): a gate-flaky event naming
// the test or a subtest, a ci-flaky event whose tests include it, or a flaky_fixes row of
// kind test. The result is in the order of names, without duplicates. It changes nothing.
func (s *Store) KnownFlakyTests(ctx context.Context, names []string) ([]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	known := map[string]bool{}
	add := func(t string) {
		top, _, _ := strings.Cut(t, "/")
		known[top] = true
	}

	rows, err := s.db.QueryContext(ctx, `SELECT e.kind, e.data FROM events e
		WHERE e.kind IN ('gate-flaky', 'ci-flaky') AND `+s.repoTaskCond("e.task_id")+` ORDER BY e.seq`,
		s.repoArgs()...)
	if err != nil {
		return nil, fmt.Errorf("read the flaky events to find the known flaky tests: %w; check the mill database", err)
	}
	defer rows.Close()
	for rows.Next() {
		var kind string
		var data []byte
		if err := rows.Scan(&kind, &data); err != nil {
			return nil, fmt.Errorf("read a flaky event to find the known flaky tests: %w; check the mill database", err)
		}
		switch kind {
		case "gate-flaky":
			var d GateFlakyData
			if err := json.Unmarshal(data, &d); err != nil {
				continue // an event that cannot be read names no test
			}
			for _, ts := range d.Tests {
				for _, t := range ts {
					add(t)
				}
			}
		case "ci-flaky":
			var d CIFlakyData
			if err := json.Unmarshal(data, &d); err != nil {
				continue
			}
			for _, t := range d.Tests {
				add(t)
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read the flaky events to find the known flaky tests: %w; check the mill database", err)
	}
	rows.Close() // the store has one connection: release it before the next query

	fixes, err := s.db.QueryContext(ctx, `SELECT name FROM flaky_fixes WHERE kind = ? AND `+s.repoCond("repo_root"),
		append([]any{FlakyTest}, s.repoArgs()...)...)
	if err != nil {
		return nil, fmt.Errorf("read the flaky fixes to find the known flaky tests: %w; check the mill database", err)
	}
	defer fixes.Close()
	for fixes.Next() {
		var n string
		if err := fixes.Scan(&n); err != nil {
			return nil, fmt.Errorf("read a flaky fix to find the known flaky tests: %w; check the mill database", err)
		}
		add(n)
	}
	if err := fixes.Err(); err != nil {
		return nil, fmt.Errorf("read the flaky fixes to find the known flaky tests: %w; check the mill database", err)
	}

	var out []string
	seen := map[string]bool{}
	for _, n := range names {
		top, _, _ := strings.Cut(n, "/")
		if known[top] && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	return out, nil
}
