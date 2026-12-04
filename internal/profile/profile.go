// Package profile holds the built-in toolchain profiles: config.toml keys that teach mill how
// a Go or Gradle project checks, narrows and re-runs its tests. mill init writes the detected
// profile's keys into a new config.
package profile

import (
	"embed"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/msidorkevich/mill/internal/project"
)

//go:embed go.toml gradle.toml
var files embed.FS

// Names returns the names of the built-in profiles, sorted.
func Names() []string {
	entries, err := files.ReadDir(".")
	if err != nil {
		return nil // the embedded root always reads
	}
	var names []string
	for _, e := range entries {
		if n, ok := strings.CutSuffix(e.Name(), ".toml"); ok {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names
}

// Text returns the TOML text of the named profile: top-level config.toml keys only.
func Text(name string) (string, error) {
	if !slices.Contains(Names(), name) {
		return "", fmt.Errorf("no built-in profile %q; use one of %s", name, strings.Join(Names(), ", "))
	}
	b, err := files.ReadFile(name + ".toml")
	if err != nil {
		return "", fmt.Errorf("read built-in profile %q: %w", name, err)
	}
	return string(b), nil
}

// Detect returns the profile that fits the project at root: "go" when it holds go.mod, else
// "gradle" when it is a Gradle project (project.IsGradle), else "". It fails only when a file
// cannot be checked.
func Detect(root string) (string, error) {
	fi, err := os.Stat(filepath.Join(root, "go.mod"))
	switch {
	case err == nil && !fi.IsDir():
		return "go", nil
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return "", fmt.Errorf("check %s: %w", filepath.Join(root, "go.mod"), err)
	}
	gradle, err := project.IsGradle(root)
	if err != nil {
		return "", err
	}
	if gradle {
		return "gradle", nil
	}
	return "", nil
}
