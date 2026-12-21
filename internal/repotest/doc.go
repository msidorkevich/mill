// Package repotest holds the tests that check the repository itself: its documents, scripts,
// Makefile and sources.
//
// The package stays cacheable in every worktree of a commit. Go keys a test result on the
// absolute path and modification time of every repository file a test opens or stats, and on
// the value of every environment variable it reads, so a test that reads the checkout by path
// (or reads PWD through os.Getwd) reruns in every fresh worktree. What keeps the key stable:
//   - Tests read the repository only through repoFS, the files the module-root package embeds
//     (repofiles.go). Embedded files are hashed by content as part of the build, so a changed
//     file still reruns the tests and an unchanged one hits the cache.
//   - Scratch work (fake tools, temporary repos, make and shell subprocesses) happens under
//     t.TempDir, outside the module, on copies of the embedded files. Subprocess reads are never
//     tracked, so a subprocess must not read the checkout; the one exception is the git
//     subprocess of repoGitModes, which reads the execute bits the embedded files lack.
//   - No test calls t.Parallel, and tests read no environment variable that differs per
//     worktree or run, and no file outside the repository: not ~/.mill, ~/.claude or the network.
//
// The TestCacheInputs tests scan this package's tests, and those of internal/config and
// internal/doctor, for the inputs that differ per worktree. A new file to check is added to the
// embed pattern of repofiles.go. Check with `make cache-check`.
package repotest
