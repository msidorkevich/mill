// Package repotest holds the tests that read the repository from disk: its documents,
// scripts, Makefile and sources.
//
// The package stays cacheable. Go hashes every repository file a test opens or stats, in the
// order the test did it, so the same files read in another order give another cache key. What
// keeps the key stable:
//   - No test calls t.Parallel. Parallel tests interleave their reads, and their getenv calls
//     (t.TempDir reads TMPDIR), differently on every run.
//   - Scratch work (fake tools, temporary repos, make and shell subprocesses) happens under
//     t.TempDir, outside the module, which Go does not track. Subprocess reads are never
//     tracked, so a subprocess only sees repository files the test itself read or copied.
//   - Tests read no clock-dependent or changing environment variable and no file outside the
//     repository: not ~/.mill, ~/.claude or the network.
//
// A test that must read the repository in a new way keeps this property: read it from a
// test that is not parallel, in a deterministic order (filepath.WalkDir is sorted).
// Check with `go test ./internal/repotest/` twice: the second run says (cached).
package repotest
