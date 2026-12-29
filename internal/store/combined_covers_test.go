package store

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

func appendCombined(t *testing.T, s *Store, base, result string, heads map[string]string) {
	t.Helper()
	data := map[string]any{"base": base, "result": result}
	if heads != nil {
		data["heads"] = heads
	}
	if _, err := s.AppendEvent(context.Background(), "combined-checked", "", "", data); err != nil {
		t.Fatal(err)
	}
}

func TestGreenCombinedCoversDecidesByNewestCoveringCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ab := map[string]string{"g/a": "a1", "g/b": "b1"}
	cases := []struct {
		name   string
		events func(t *testing.T, s *Store)
		heads  map[string]string
		base   string
		want   bool
	}{
		{"green at the same heads", func(t *testing.T, s *Store) { appendCombined(t, s, "base1", "green", ab) }, ab, "base1", true},
		{"green covering a subset of its tasks", func(t *testing.T, s *Store) { appendCombined(t, s, "base1", "green", ab) },
			map[string]string{"g/a": "a1"}, "base1", true},
		{"a head moved", func(t *testing.T, s *Store) { appendCombined(t, s, "base1", "green", ab) },
			map[string]string{"g/a": "a2", "g/b": "b1"}, "base1", false},
		{"newest covering check red", func(t *testing.T, s *Store) {
			appendCombined(t, s, "base1", "green", ab)
			appendCombined(t, s, "base1", "red", ab)
		}, ab, "base1", false},
		{"newer green after red", func(t *testing.T, s *Store) {
			appendCombined(t, s, "base1", "red", ab)
			appendCombined(t, s, "base1", "green", ab)
		}, ab, "base1", true},
		{"a task not covered", func(t *testing.T, s *Store) { appendCombined(t, s, "base1", "green", ab) },
			map[string]string{"g/a": "a1", "g/c": "c1"}, "base1", false},
		{"older check recorded without heads", func(t *testing.T, s *Store) { appendCombined(t, s, "base1", "green", nil) }, ab, "base1", false},
		{"newer check not covering is skipped", func(t *testing.T, s *Store) {
			appendCombined(t, s, "base1", "green", ab)
			appendCombined(t, s, "base1", "red", map[string]string{"g/c": "c1", "g/d": "d1"})
		}, ab, "base1", true},
		{"base differs", func(t *testing.T, s *Store) { appendCombined(t, s, "base1", "green", ab) }, ab, "base2", false},
		{"no checks", func(t *testing.T, s *Store) {}, ab, "base1", false},
		{"no tasks", func(t *testing.T, s *Store) { appendCombined(t, s, "base1", "green", ab) }, map[string]string{}, "base1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			c.events(t, s)
			got, err := s.GreenCombinedCovers(ctx, c.heads, c.base)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("GreenCombinedCovers = %v, want %v", got, c.want)
			}
		})
	}
}

func appendRedWithProbes(t *testing.T, s *Store, base string, heads map[string]string, probes any) {
	t.Helper()
	data := map[string]any{"base": base, "result": "red", "heads": heads, "culprit": "g/c", "probes": probes}
	if _, err := s.AppendEvent(context.Background(), "combined-checked", "", "", data); err != nil {
		t.Fatal(err)
	}
}

func TestGreenCombinedCoversCountsAGreenProbeOfARedCheck(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	abc := map[string]string{"g/a": "a1", "g/b": "b1", "g/c": "c1"}
	ab := map[string]string{"g/a": "a1", "g/b": "b1"}
	probe := func(result string, branches ...string) map[string]any {
		return map[string]any{"branches": branches, "result": result}
	}
	cases := []struct {
		name   string
		probes any
		heads  map[string]string
		base   string
		want   bool
	}{
		{"green probe holding exactly the pair",
			[]any{probe("green"), probe("green", "g/a", "g/b"), probe("red", "g/a", "g/b", "g/c")}, ab, "base1", true},
		{"green probe missing one of the pair",
			[]any{probe("green"), probe("green", "g/a"), probe("red", "g/a", "g/c")}, ab, "base1", false},
		{"event head older than the current head",
			[]any{probe("green", "g/a", "g/b"), probe("red", "g/a", "g/b", "g/c")},
			map[string]string{"g/a": "a2", "g/b": "b1"}, "base1", false},
		{"event base differs",
			[]any{probe("green", "g/a", "g/b"), probe("red", "g/a", "g/b", "g/c")}, ab, "base2", false},
		{"only a red probe holds the pair",
			[]any{probe("green", "g/a"), probe("red", "g/a", "g/b")}, ab, "base1", false},
		{"probe noted green on re-run is not green",
			[]any{map[string]any{"branches": []string{"g/a", "g/b"}, "result": "red", "note": "green on re-run"}}, ab, "base1", false},
		{"no probes", nil, ab, "base1", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			s := newStore(t)
			appendRedWithProbes(t, s, "base1", abc, c.probes)
			got, err := s.GreenCombinedCovers(ctx, c.heads, c.base)
			if err != nil {
				t.Fatal(err)
			}
			if got != c.want {
				t.Fatalf("GreenCombinedCovers = %v, want %v", got, c.want)
			}
		})
	}
}

func TestGreenCombinedCoversFailsOnUnreadableProbes(t *testing.T) {
	t.Parallel()
	s := newStore(t)
	ab := map[string]string{"g/a": "a1", "g/b": "b1"}
	appendRedWithProbes(t, s, "base1", ab, "not a list")
	ev, ok, err := s.LatestEvent(context.Background(), "combined-checked")
	if err != nil || !ok {
		t.Fatalf("LatestEvent = %v, %v", ok, err)
	}
	_, err = s.GreenCombinedCovers(context.Background(), ab, "base1")
	if err == nil || !strings.Contains(err.Error(), fmt.Sprintf("event %d", ev.Seq)) {
		t.Fatalf("GreenCombinedCovers err = %v, want an error naming event %d", err, ev.Seq)
	}
}
