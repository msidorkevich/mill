package testenv

import (
	"errors"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// repotmplGitErr runs git in dir with a fixed identity and returns its trimmed output.
func repotmplGitErr(dir string, args ...string) (string, error) {
	cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		return "", errors.Join(errors.New("git "+strings.Join(args, " ")+": "+string(out)), err)
	}
	return strings.TrimSpace(string(out)), nil
}

// repotmplGit is repotmplGitErr that fails the test on an error.
func repotmplGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	out, err := repotmplGitErr(dir, args...)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// repotmplOld is the modification time of the template's old.txt.
var repotmplOld = time.Date(2020, 2, 3, 4, 5, 6, 789000000, time.UTC)

// repotmplBuild makes dir/root, with one commit pushed to its origin dir/remote.git.
func repotmplBuild(dir string) error {
	root, bare := filepath.Join(dir, "root"), filepath.Join(dir, "remote.git")
	for _, args := range [][]string{
		{"init", "-q", "--bare", "-b", "main", bare},
		{"init", "-q", "-b", "main", root},
		{"-C", root, "remote", "add", "origin", bare},
	} {
		if _, err := repotmplGitErr(dir, args...); err != nil {
			return err
		}
	}
	old := filepath.Join(root, "old.txt")
	if err := errors.Join(
		os.Mkdir(filepath.Join(root, "sub"), 0o750),
		os.WriteFile(old, []byte("old\n"), 0o644),
		writeClosed(filepath.Join(root, "sub", "run.sh"), []byte("#!/bin/sh\n")),
		os.Symlink("sub/run.sh", filepath.Join(root, "link")),
		os.Chtimes(old, repotmplOld, repotmplOld),
	); err != nil {
		return err
	}
	for _, args := range [][]string{{"add", "-A"}, {"commit", "-q", "-m", "first"}, {"push", "-q", "-u", "origin", "main"}} {
		if _, err := repotmplGitErr(root, args...); err != nil {
			return err
		}
	}
	return nil
}

// repotmplShared is the template of the tests that need no template of their own.
var repotmplShared = NewRepoTemplate(repotmplBuild)

// repotmplSnapshot returns mode, modification time and content of everything under dir.
func repotmplSnapshot(t *testing.T, dir string) map[string]string {
	t.Helper()
	snap := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		desc := info.Mode().String()
		switch {
		case info.Mode().IsRegular():
			body, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			desc += " " + info.ModTime().String() + " " + string(body)
		case info.Mode()&fs.ModeSymlink != 0:
			target, err := os.Readlink(path)
			if err != nil {
				return err
			}
			desc += " " + target
		default:
			desc += " " + info.ModTime().String()
		}
		rel, err := filepath.Rel(dir, path)
		snap[rel] = desc
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return snap
}

// repotmplSame fails the test for every path that differs between two snapshots.
func repotmplSame(t *testing.T, what string, got, want map[string]string) {
	t.Helper()
	for path, w := range want {
		if g, ok := got[path]; !ok {
			t.Errorf("%s: %s is missing", what, path)
		} else if g != w {
			t.Errorf("%s: %s = %q, want %q", what, path, g, w)
		}
	}
	for path := range got {
		if _, ok := want[path]; !ok {
			t.Errorf("%s: unexpected %s", what, path)
		}
	}
}

func TestRepoTemplateBuildsOnceForParallelCopies(t *testing.T) {
	t.Parallel()
	var builds atomic.Int32
	tmpl := NewRepoTemplate(func(dir string) error {
		builds.Add(1)
		return os.WriteFile(filepath.Join(dir, "f"), []byte("built"), 0o644)
	})
	if n := builds.Load(); n != 0 {
		t.Fatalf("build ran %d times before the first copy, want it to run lazily", n)
	}
	const copies = 8
	dirs := make([]string, copies)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range dirs {
		wg.Go(func() {
			<-start
			dirs[i] = tmpl.Copy(t)
		})
	}
	close(start)
	wg.Wait()
	dirs = append(dirs, tmpl.Copy(t))
	if n := builds.Load(); n != 1 {
		t.Errorf("build ran %d times, want once", n)
	}
	seen := map[string]bool{}
	for _, dir := range dirs {
		if seen[dir] {
			t.Errorf("two copies share the directory %s", dir)
		}
		seen[dir] = true
		if b, err := os.ReadFile(filepath.Join(dir, "f")); err != nil || string(b) != "built" {
			t.Errorf("copy %s holds f = %q (%v), want the built content", dir, b, err)
		}
	}
}

func TestRepoTemplateChangesInACopyStayInThatCopy(t *testing.T) {
	t.Parallel()
	var template string
	tmpl := NewRepoTemplate(func(dir string) error {
		template = dir
		return repotmplBuild(dir)
	})
	a, b := tmpl.Copy(t), tmpl.Copy(t)
	templateBefore, bBefore := repotmplSnapshot(t, template), repotmplSnapshot(t, b)

	root := filepath.Join(a, "root")
	// Written in place: a hard link would carry the change into the template.
	if err := os.WriteFile(filepath.Join(root, "old.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	repotmplGit(t, root, "commit", "-q", "-a", "-m", "second")
	repotmplGit(t, root, "config", "mill.test", "changed")
	repotmplGit(t, root, "push", "-q", "origin", "main")

	head := repotmplGit(t, root, "rev-parse", "HEAD")
	if got := repotmplGit(t, filepath.Join(a, "remote.git"), "rev-parse", "main"); got != head {
		t.Errorf("main of the copied remote = %s, want the pushed commit %s", got, head)
	}
	repotmplSame(t, "template", repotmplSnapshot(t, template), templateBefore)
	repotmplSame(t, "other copy", repotmplSnapshot(t, b), bBefore)
	if got := repotmplGit(t, filepath.Join(tmpl.Copy(t), "root"), "log", "--format=%s"); got != "first" {
		t.Errorf("log of a later copy = %q, want only the template's commit", got)
	}
}

func TestRepoTemplateOriginPointsAtTheCopiedRemote(t *testing.T) {
	t.Parallel()
	dir := repotmplShared.Copy(t)
	if resolved, err := filepath.EvalSymlinks(dir); err != nil || resolved != dir {
		t.Errorf("copy = %s, resolves to %s (%v), want a resolved path", dir, resolved, err)
	}
	root, bare := filepath.Join(dir, "root"), filepath.Join(dir, "remote.git")
	if got := repotmplGit(t, root, "remote", "get-url", "origin"); got != bare {
		t.Fatalf("origin = %s, want %s", got, bare)
	}
	repotmplGit(t, root, "push", "-q", "origin", "main:pushed")
	if got, want := repotmplGit(t, bare, "rev-parse", "pushed"), repotmplGit(t, root, "rev-parse", "HEAD"); got != want {
		t.Errorf("pushed branch in the copied remote = %s, want %s", got, want)
	}
}

func TestRepoTemplateFreshCopyIsClean(t *testing.T) {
	t.Parallel()
	// git status refreshes the index, so each command gets a copy of its own.
	for _, args := range [][]string{
		{"diff-files", "--quiet"},
		{"diff-index", "--quiet", "HEAD"},
		{"status", "--porcelain"},
		{"fsck", "--strict"},
	} {
		t.Run(args[0], func(t *testing.T) {
			t.Parallel()
			dir := repotmplShared.Copy(t)
			if out := repotmplGit(t, filepath.Join(dir, "root"), args...); args[0] == "status" && out != "" {
				t.Errorf("git status --porcelain = %q, want a clean tree", out)
			}
			if args[0] == "fsck" {
				repotmplGit(t, filepath.Join(dir, "remote.git"), args...)
			}
		})
	}
}

// Not parallel: it sets the environment.
func TestRepoTemplateCopyIgnoresARepositoryNamedInTheEnvironment(t *testing.T) {
	other := repotmplShared.Copy(t)
	before := repotmplSnapshot(t, other)
	t.Setenv("GIT_DIR", filepath.Join(other, "root", ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, "root", ".git", "index"))
	dir := repotmplShared.Copy(t)
	for _, k := range []string{"GIT_DIR", "GIT_INDEX_FILE"} {
		if err := os.Unsetenv(k); err != nil {
			t.Fatal(err)
		}
	}
	repotmplGit(t, filepath.Join(dir, "root"), "diff-files", "--quiet")
	repotmplSame(t, "repository in GIT_DIR", repotmplSnapshot(t, other), before)
}

func TestRepoTemplateCopyKeepsModesTimesAndSymlinks(t *testing.T) {
	t.Parallel()
	var template string
	tmpl := NewRepoTemplate(func(dir string) error {
		template = dir
		ro := filepath.Join(dir, "ro")
		return errors.Join(
			os.Mkdir(filepath.Join(dir, "empty"), 0o700),
			writeClosed(filepath.Join(dir, "run.sh"), []byte("#!/bin/sh\n")),
			os.WriteFile(ro, []byte("read-only"), 0o600),
			os.Chmod(ro, 0o444),
			os.Chtimes(ro, repotmplOld, repotmplOld),
			os.Symlink("run.sh", filepath.Join(dir, "link")),
			os.Symlink("missing", filepath.Join(dir, "dangling")),
			// Outside a repository a config file is an ordinary file.
			os.WriteFile(filepath.Join(dir, "config"), []byte(dir), 0o644),
			os.Chtimes(filepath.Join(dir, "empty"), repotmplOld, repotmplOld),
		)
	})
	dir := tmpl.Copy(t)
	repotmplSame(t, "copy", repotmplSnapshot(t, dir), repotmplSnapshot(t, template))
	info, err := os.Stat(filepath.Join(dir, "ro"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode() != 0o444 || !info.ModTime().Equal(repotmplOld) {
		t.Errorf("ro has mode %s and time %s, want 0444 and %s", info.Mode(), info.ModTime(), repotmplOld)
	}
}

func TestRepoTemplateBuildErrorFailsEveryCopy(t *testing.T) {
	t.Parallel()
	builds := 0
	tmpl := NewRepoTemplate(func(string) error {
		builds++
		return errors.New("no space for the fixture")
	})
	for range 2 {
		fake := &repotmplFakeTB{cpxFakeTB: cpxFakeTB{TB: t}}
		cpxRun(func() { tmpl.Copy(fake) })
		if !fake.fatal || !strings.Contains(fake.msg, "no space for the fixture") {
			t.Errorf("fatal = %v, message = %q, want a failure with the build's error", fake.fatal, fake.msg)
		}
	}
	if builds != 1 {
		t.Errorf("build ran %d times, want once", builds)
	}
}

func TestRepoTemplateCopyRejectsAnUnsupportedFileType(t *testing.T) {
	t.Parallel()
	tmpl := NewRepoTemplate(func(dir string) error {
		return syscall.Mkfifo(filepath.Join(dir, "pipe"), 0o600)
	})
	fake := &repotmplFakeTB{cpxFakeTB: cpxFakeTB{TB: t}}
	cpxRun(func() { tmpl.Copy(fake) })
	if !fake.fatal || !strings.Contains(fake.msg, "pipe has the unsupported file type") {
		t.Errorf("fatal = %v, message = %q, want a failure naming the pipe", fake.fatal, fake.msg)
	}
}

// repotmplFakeTB is a cpxFakeTB that also records Fatal.
type repotmplFakeTB struct{ cpxFakeTB }

func (f *repotmplFakeTB) Fatal(args ...any) {
	f.Fatalf("%v", args)
}
