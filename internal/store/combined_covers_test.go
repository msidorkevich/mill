package store

import (
	"context"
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
