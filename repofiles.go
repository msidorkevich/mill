// Package mill holds the repository files that internal/repotest checks, embedded so that its
// tests read them from the test binary instead of from disk.
//
// The go test cache keys a result on the absolute path and modification time of every
// repository file a test opens or stats, so a test reading the checkout from disk reruns in
// every fresh worktree. Embedded files are part of the build instead: their content is hashed,
// not their path, and a changed file still reruns the tests that embed it.
package mill

import "embed"

// Files is the module's tracked content that internal/repotest reads: the documents, the
// Makefile, the scripts, the CI workflow and every Go source. Paths are relative to the module
// root, with forward slashes.
//
//go:embed *.go *.md LICENSE go.mod Makefile cmd docs hooks internal scripts .github/workflows/check.yml
var Files embed.FS
