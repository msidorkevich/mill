package project

import (
	"os"
	"path/filepath"
	"testing"
)

func TestIsGradle(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name  string
		files []string
		want  bool
	}{
		{"wrapper and settings kts", []string{"gradlew", "settings.gradle.kts"}, true},
		{"wrapper and build groovy", []string{"gradlew", "build.gradle"}, true},
		{"wrapper and settings groovy", []string{"gradlew", "settings.gradle"}, true},
		{"wrapper and build kts", []string{"gradlew", "build.gradle.kts"}, true},
		{"no wrapper", []string{"build.gradle"}, false},
		{"no build file", []string{"gradlew"}, false},
		{"empty", nil, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			root := t.TempDir()
			for _, f := range c.files {
				if err := os.WriteFile(filepath.Join(root, f), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			got, err := IsGradle(root)
			if err != nil || got != c.want {
				t.Fatalf("IsGradle = %v, %v; want %v", got, err, c.want)
			}
		})
	}
}

func TestIsGradleReportsStatFailure(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	// A regular file used as a directory makes stat fail with ENOTDIR, not not-exist.
	f := filepath.Join(root, "file")
	if err := os.WriteFile(f, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if got, err := IsGradle(f); err == nil || got {
		t.Fatalf("IsGradle(file) = %v, %v; want false and an error", got, err)
	}
}
