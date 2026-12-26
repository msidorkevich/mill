package cli

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestBinaryStaleComparesMtimes(t *testing.T) {
	t.Parallel()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	write := func(name string, at time.Time) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
		return p
	}
	exe := write("exe", base)
	cases := []struct {
		name string
		bin  string
		want bool
	}{
		{"newer bin/mill is stale", write("newer", base.Add(time.Minute)), true},
		{"older bin/mill is not stale", write("older", base.Add(-time.Minute)), false},
		{"equal mtime is not stale", write("same", base), false},
		{"missing bin/mill is not stale", filepath.Join(dir, "missing"), false},
	}
	for _, c := range cases {
		got, err := binaryStale(exe, c.bin)
		if err != nil || got != c.want {
			t.Errorf("%s: binaryStale = %v, %v; want %v, nil", c.name, got, err, c.want)
		}
	}
	if got, err := binaryStale(filepath.Join(dir, "no-exe"), write("b", base)); err == nil || got {
		t.Errorf("a missing executable: binaryStale = %v, %v; want an error", got, err)
	}
}
