// Package repotest holds the tests that read the repository from disk: its documents,
// scripts, Makefile and sources. Their result depends on files outside the package, so the
// package is expected to run every time rather than come from the test cache. It is the one
// package listed in scripts/cachecheck-allowed.txt for that reason.
package repotest
