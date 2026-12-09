package plan

import "testing"

func TestGlobsOverlapBracketClass(t *testing.T) {
	tests := []struct {
		x, y string
		want bool
	}{
		{"src/[ab].go", "src/a.go", true},
		{"src/a.go", "src/[ab].go", true},
		{"src/[ab].go", "src/c.go", false},
		{"src/[ab].go", "src/*.go", true},
		{"src/[^a].go", "src/b.go", true},
	}
	for _, tt := range tests {
		if got := GlobsOverlap(tt.x, tt.y); got != tt.want {
			t.Errorf("GlobsOverlap(%q, %q) = %v; want %v", tt.x, tt.y, got, tt.want)
		}
	}
}

func TestGlobsOverlapEscapedPattern(t *testing.T) {
	tests := []struct {
		x, y string
		want bool
	}{
		// `\.` matches a literal dot, so the pattern names src/a.go.
		{`src/a\.go`, "src/a.go", true},
		{"src/a.go", `src/a\.go`, true},
		// `\*` matches a literal star only.
		{`src/\*.go`, "src/*.go", true},
		{`src/\*.go`, "src/b.go", false},
		{`src/a\.go`, "src/b.go", false},
	}
	for _, tt := range tests {
		if got := GlobsOverlap(tt.x, tt.y); got != tt.want {
			t.Errorf("GlobsOverlap(%q, %q) = %v; want %v", tt.x, tt.y, got, tt.want)
		}
	}
}
