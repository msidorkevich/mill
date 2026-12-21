package repotest

import (
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill"
	"github.com/msidorkevich/mill/internal/testenv"
)

// repoFS is the repository content the tests check, embedded by the module-root package, with
// paths relative to the module root. Reading it instead of the checkout keeps the package's
// results cacheable in every worktree of a commit (see doc.go).
var repoFS fs.FS = mill.Files

// repoFile returns the content of the repository file name (relative to the module root, with
// forward slashes). Failures end the test.
func repoFile(t testing.TB, name string) []byte {
	t.Helper()
	data, err := fs.ReadFile(repoFS, name)
	if err != nil {
		t.Fatalf("read %s from the embedded repository: %v; embed it in the module root's repofiles.go", name, err)
	}
	return data
}

// repoWriteFiles copies the repository files names into dir, keeping their relative paths.
// Scripts are written executable. Failures end the test.
func repoWriteFiles(t *testing.T, dir string, names ...string) {
	t.Helper()
	for _, name := range names {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if strings.HasSuffix(name, ".sh") {
			testenv.WriteExecutable(t, path, repoFile(t, name))
		} else if err := os.WriteFile(path, repoFile(t, name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// repoModuleDir is the module root relative to the package directory, where go test runs the
// tests. Only git sees it (through -C): the test process itself never opens or stats it.
const repoModuleDir = "../.."

// repoGitModes returns the file mode git records for each tracked file named, as `git ls-files
// --stage` prints it (100644 or 100755). The embedded files carry no mode, so the execute bit is
// taken from git, in a subprocess the test cache does not track. It fails when git cannot answer
// or a file is not tracked, since then the mode cannot be checked.
func repoGitModes(names ...string) (map[string]string, error) {
	// git -C, not cmd.Dir: os/exec stats a Dir (the module root, whose modification time differs
	// per worktree) and, with a nil Env, resolves it through os.Getwd, which reads PWD. Both are
	// cache inputs that would make the package rerun in every fresh worktree.
	cmd := exec.Command("git", append([]string{"-C", repoModuleDir, "ls-files", "--stage", "--"}, names...)...)
	out, err := cmd.Output()
	if err != nil {
		var stderr string
		if ee, ok := err.(*exec.ExitError); ok {
			stderr = string(ee.Stderr)
		}
		return nil, fmt.Errorf("git ls-files --stage in the module root: %v %s; run the tests from a git checkout", err, stderr)
	}
	modes := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		meta, path, ok := strings.Cut(line, "\t")
		if !ok {
			continue
		}
		if f := strings.Fields(meta); len(f) > 0 {
			modes[path] = f[0]
		}
	}
	for _, name := range names {
		if _, ok := modes[name]; !ok {
			return nil, fmt.Errorf("git does not track %s: its mode cannot be checked; add it with git add", name)
		}
	}
	return modes, nil
}
