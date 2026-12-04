package project

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// IsGradle reports whether root is a Gradle project: it holds a gradlew file and one of
// settings.gradle, settings.gradle.kts, build.gradle or build.gradle.kts. It returns an
// error only when a stat fails for a reason other than the file not existing.
func IsGradle(root string) (bool, error) {
	has, err := fileExists(filepath.Join(root, "gradlew"))
	if err != nil || !has {
		return false, err
	}
	for _, name := range []string{"settings.gradle", "settings.gradle.kts", "build.gradle", "build.gradle.kts"} {
		has, err := fileExists(filepath.Join(root, name))
		if err != nil {
			return false, err
		}
		if has {
			return true, nil
		}
	}
	return false, nil
}

func fileExists(path string) (bool, error) {
	fi, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("check %s: %w", path, err)
	}
	return !fi.IsDir(), nil
}
