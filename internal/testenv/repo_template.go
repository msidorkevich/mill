package testenv

import (
	"bytes"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
)

// RepoTemplate is a directory of git repositories that is built once per test binary and
// copied for every test that needs it, which is much cheaper than running git init, commit
// and clone again each time. Hold it in a package variable of the test package.
type RepoTemplate struct {
	dir func() (string, error) // builds the template on the first call
}

// NewRepoTemplate returns a template with the contents build makes in the empty directory it
// is given. build may create several repositories there, for example dir/root and
// dir/remote.git with origin of dir/root pointing at dir/remote.git. It runs at the first
// Copy, once; its error fails every test that calls Copy.
//
// build must not depend on a test's own environment (GIT_* set with t.Setenv): it runs in the
// environment of whichever test asks first, and its result is shared by all of them.
//
// Linked worktrees (git worktree add) are not supported in a template, nor is anything else
// that keeps an absolute path of the template outside a repository's config files (a .git
// file, objects/info/alternates, a symlink): the copy would still point at the template.
func NewRepoTemplate(build func(dir string) error) *RepoTemplate {
	return &RepoTemplate{dir: sync.OnceValues(func() (string, error) {
		// The fixed end of the name keeps one template's path from being a prefix of another's.
		dir, err := templateDir("mill-repo-template-*-dir", "repository template")
		if err != nil {
			return "", err
		}
		// git writes resolved paths into some configs, so build only sees the resolved one.
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return "", fmt.Errorf("resolve the repository template's directory: %w", err)
		}
		if err := build(dir); err != nil {
			return "", fmt.Errorf("build the repository template: %w", err)
		}
		return dir, nil
	})}
}

// Copy returns a new directory under t.TempDir(), with symlinks resolved, that holds a copy
// of the template: files, directories and symlinks with their modes, and the modification
// times of files and directories. Paths of the template in the config files of its
// repositories name the copy instead, so a remote inside the template is the copied one. The
// index of every copied work tree is refreshed. Failures end the test.
func (r *RepoTemplate) Copy(t testing.TB) string {
	t.Helper()
	src, err := r.dir()
	if err != nil {
		t.Fatal(err)
	}
	tmp, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve the test's temporary directory: %v", err)
	}
	c := repoCopy{src: src, dst: filepath.Join(tmp, "repos")}
	if err := c.copyDir(c.src, c.dst); err != nil {
		t.Fatalf("copy the repository template: %v", err)
	}
	for _, dir := range c.workTrees {
		// The index holds the inode and change time of the template's files. Plumbing such as
		// git diff-files takes a difference there for a modification.
		cmd := exec.CommandContext(HangContext(t), "git", "update-index", "-q", "--refresh")
		cmd.Dir = dir
		cmd.Env = withoutRepoEnv(os.Environ())
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("refresh the index of the copied repository %s: git update-index: %v\n%s", dir, err, out)
		}
	}
	return c.dst
}

// repoCopy is one copy of the template directory src to dst.
type repoCopy struct {
	src, dst  string
	workTrees []string // copied work trees that have an index
}

// copyDir copies the directory from to the new directory to.
func (c *repoCopy) copyDir(from, to string) error {
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	entries, err := os.ReadDir(from)
	if err != nil {
		return err
	}
	if err := os.Mkdir(to, 0o700); err != nil {
		return err
	}
	has := func(name string) bool {
		return slices.ContainsFunc(entries, func(e fs.DirEntry) bool { return e.Name() == name })
	}
	gitDir := has("HEAD") && has("objects") && has("refs")
	if gitDir && filepath.Base(to) == ".git" && has("index") {
		c.workTrees = append(c.workTrees, filepath.Dir(to))
	}
	for _, e := range entries {
		src, dst := filepath.Join(from, e.Name()), filepath.Join(to, e.Name())
		switch e.Type() {
		case fs.ModeDir:
			err = c.copyDir(src, dst)
		case fs.ModeSymlink:
			var target string
			if target, err = os.Readlink(src); err == nil {
				err = os.Symlink(target, dst)
			}
		case 0:
			err = c.copyFile(src, dst, gitDir && (e.Name() == "config" || e.Name() == "config.worktree"))
		default:
			err = fmt.Errorf("%s has the unsupported file type %s: a template holds only files, directories and symlinks", src, e.Type())
		}
		if err != nil {
			return err
		}
	}
	// Last, because the entries above need a writable directory and change its time.
	return copyMeta(to, info)
}

// copyFile copies the regular file from to the new file to. In a git config file it replaces
// the template's path with the copy's.
func (c *repoCopy) copyFile(from, to string, gitConfig bool) error {
	info, err := os.Stat(from)
	if err != nil {
		return err
	}
	body, err := os.ReadFile(from)
	if err != nil {
		return err
	}
	if gitConfig {
		// git escapes these two characters in config values.
		esc := strings.NewReplacer(`\`, `\\`, `"`, `\"`)
		body = bytes.ReplaceAll(body, []byte(esc.Replace(c.src)), []byte(esc.Replace(c.dst)))
	}
	if err := writeForkSafe(to, body); err != nil {
		return err
	}
	return copyMeta(to, info)
}

// writeForkSafe writes body to the new file name under syscall.ForkLock, so no child forked
// meanwhile holds it open for writing: a copied hook can be run at once (see WriteExecutable).
func writeForkSafe(name string, body []byte) error {
	syscall.ForkLock.RLock()
	defer syscall.ForkLock.RUnlock()
	return os.WriteFile(name, body, 0o600)
}

// copyMeta gives the file or directory at path the mode and modification time in info.
func copyMeta(path string, info fs.FileInfo) error {
	if err := os.Chmod(path, info.Mode()); err != nil {
		return err
	}
	return os.Chtimes(path, info.ModTime(), info.ModTime())
}

// repoEnv are the variables that point git at another repository than the one it runs in.
var repoEnv = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX"}

// withoutRepoEnv returns env without repoEnv.
func withoutRepoEnv(env []string) []string {
	return slices.DeleteFunc(env, func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(repoEnv, name)
	})
}
