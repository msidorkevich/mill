package globx

import "testing"

func TestMatchDoubleStar(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"**", "a/b/c.go", true},
		{"**/b.go", "b.go", true},
		{"**/b.go", "x/y/b.go", true},
		{"**/b.go", "x/c.go", false},
		{"a/**/b.go", "a/b.go", true},
		{"a/**/b.go", "a/x/y/b.go", true},
		{"a/**/b.go", "c/x/b.go", false},
		{"a/**/**/b.go", "a/x/b.go", true},
		{"a/**", "a/x/y.go", true},
		{"a/**", "a", true},
		{"a/**", "b/x.go", false},
		{"reports/**/*.xml", "reports/junit.xml", true},
		{"reports/**/*.xml", "reports/a/b/junit.xml", true},
		{"reports/**/*.xml", "reports/a/junit.json", false},
		{"a/*.go", "a/b.go", true},
		{"a/*.go", "a/x/b.go", false},
		{"a/?.go", "a/b.go", true},
		{"a/?.go", "a/bc.go", false},
		{"*", "a/b", false},
		{"a/b.go", "a/b.go", true},
		{"a/b.go", "a/c.go", false},
	}
	for _, c := range cases {
		if got := Match(c.pat, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v; want %v", c.pat, c.path, got, c.want)
		}
	}
}

func TestMatchCharacterClass(t *testing.T) {
	t.Parallel()
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"src/[ab].go", "src/a.go", true},
		{"src/[ab].go", "src/b.go", true},
		{"src/[ab].go", "src/c.go", false},
		{"src/[^a].go", "src/b.go", true},
		{"src/[^a].go", "src/a.go", false},
		{"**/[ab].go", "x/y/a.go", true},
		{`src/a\.go`, "src/a.go", true},
		{"src/[", "src/[", false}, // malformed pattern matches nothing
	}
	for _, c := range cases {
		if got := Match(c.pat, c.path); got != c.want {
			t.Errorf("Match(%q, %q) = %v; want %v", c.pat, c.path, got, c.want)
		}
	}
}

func TestOverlap(t *testing.T) {
	t.Parallel()
	cases := []struct {
		x, y string
		want bool
	}{
		{"a/x.go", "a/x.go", true},
		{"a/x.go", "a/*.go", true},
		{"internal/store/**", "internal/store/tasks.go", true},
		{"**", "anything/at/all.go", true},
		{"docs/**", "docs/a/b/c.md", true},
		{"a/**/z.go", "a/b/c/z.go", true},
		{"a/**/z.go", "a/z.go", true},
		{"a/x.go", "a/y.go", false},
		{"internal/store/**", "internal/cli/**", false},
		{"docs/a.md", "docs/b/**", false},
		{"a/*.go", "a/b/x.go", false},
		{"src/[ab].go", "src/a.go", true},
		{"src/[ab].go", "src/c.go", false},
		{"src/[ab].go", "src/*.go", true},
		{"src/[^a].go", "src/b.go", true},
		{`src/a\.go`, "src/a.go", true},
		{`src/\*.go`, "src/*.go", true},
		{`src/\*.go`, "src/b.go", false},
	}
	for _, c := range cases {
		if got := Overlap(c.x, c.y); got != c.want {
			t.Errorf("Overlap(%q, %q) = %v; want %v", c.x, c.y, got, c.want)
		}
		if got := Overlap(c.y, c.x); got != c.want {
			t.Errorf("Overlap(%q, %q) = %v; want %v", c.y, c.x, got, c.want)
		}
	}
}
