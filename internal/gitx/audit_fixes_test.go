package gitx

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/testenv"
)

// gxfixWrite writes body to name in dir.
func gxfixWrite(t *testing.T, dir, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// gxfixDumpGit installs a fake git that writes its environment to env.txt and its arguments,
// one per line, to args.txt in the returned directory.
func gxfixDumpGit(t *testing.T) string {
	t.Helper()
	out := t.TempDir()
	path := filepath.Join(t.TempDir(), "git")
	testenv.WriteExecutable(t, path, []byte(`#!/bin/sh
env > "`+out+`/env.txt"
for a in "$@"; do printf '%s\n' "$a"; done > "`+out+`/args.txt"
`))
	prev := Bin()
	binPath = path
	t.Cleanup(func() { binPath = prev })
	return out
}

// gxfixLines reads file and returns its lines.
func gxfixLines(t *testing.T, file string) []string {
	t.Helper()
	b, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSuffix(string(b), "\n"), "\n")
}

func TestConflictMarkersIgnoreSetextUnderline(t *testing.T) {
	t.Parallel()
	dir := repo(t)
	commitFile(t, dir, "README.md", "Install\n=======\n\nRun it.\n", "readme")
	got, err := HasConflictMarkers(context.Background(), dir, []string{"README.md"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 0 {
		t.Fatalf("marked = %v, want none for a setext underline", got)
	}
}

func TestConflictMarkersReportRealConflictBlock(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	gxfixWrite(t, dir, "README.md", "Install\n=======\n<<<<<<< HEAD\na\n=======\nb\n>>>>>>> feat\n")
	gxfixWrite(t, dir, "lone.txt", "x\n<<<<<<<\ny\n")
	gxfixWrite(t, dir, "closed.txt", "<<<<<<< HEAD\na\n=======\nb\n>>>>>>> feat\nLicense\n=======\n")
	got, err := HasConflictMarkers(context.Background(), dir, []string{"README.md", "lone.txt", "closed.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != "README.md,lone.txt,closed.txt" {
		t.Fatalf("marked = %v, want all three files", got)
	}
}

func TestChangedFilesReportsBothPathsOfRename(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir := repo(t)
	base := commitFile(t, dir, "a.go", "package a\n\nfunc A() {}\n", "add a.go")
	mustRun(t, ctx, dir, "mv", "a.go", "b.go")
	if _, err := CommitAll(ctx, dir, "rename"); err != nil {
		t.Fatal(err)
	}
	got, err := ChangedFiles(ctx, dir, base)
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	if strings.Join(got, ",") != "a.go,b.go" {
		t.Fatalf("ChangedFiles = %v, want [a.go b.go]", got)
	}
}

func TestGitChildReceivesSSHCommand(t *testing.T) {
	// Serial: sets process environment and swaps the git binary.
	pass := map[string]string{
		"GIT_SSH_COMMAND":    "ssh -i /tmp/key",
		"GIT_ASKPASS":        "/bin/askpass",
		"GIT_CONFIG_GLOBAL":  "/tmp/gitconfig",
		"GIT_CONFIG_COUNT":   "1",
		"GIT_CONFIG_KEY_0":   "core.sshCommand",
		"GIT_CONFIG_VALUE_0": "ssh -v",
	}
	for k, v := range pass {
		t.Setenv(k, v)
	}
	out := gxfixDumpGit(t)
	if _, err := Run(context.Background(), t.TempDir(), "fetch"); err != nil {
		t.Fatal(err)
	}
	env := gxfixLines(t, filepath.Join(out, "env.txt"))
	for k, v := range pass {
		if !slices.Contains(env, k+"="+v) {
			t.Errorf("child git env lacks %s=%s", k, v)
		}
	}
	if !slices.Contains(env, "GIT_TERMINAL_PROMPT=0") {
		t.Error("child git env lacks GIT_TERMINAL_PROMPT=0")
	}
}

func TestGitChildDropsGitDir(t *testing.T) {
	// Serial: sets process environment.
	ctx := context.Background()
	mine := repo(t)
	other := repo(t)
	commitFile(t, other, "other.txt", "other\n", "other commit")
	want := mustRun(t, ctx, mine, "rev-parse", "HEAD")

	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	got, err := RevParse(ctx, mine, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("HEAD = %s, want %s: GIT_DIR redirected mill's git call", got, want)
	}

	dropped := []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_OBJECT_DIRECTORY",
		"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE", "GIT_PREFIX", "GIT_COMMON_DIR",
		"GIT_CEILING_DIRECTORIES", "GIT_DISCOVERY_ACROSS_FILESYSTEM", "GIT_QUARANTINE_PATH"}
	for _, k := range dropped {
		t.Setenv(k, "/elsewhere")
	}
	out := gxfixDumpGit(t)
	if _, err := Run(ctx, t.TempDir(), "status"); err != nil {
		t.Fatal(err)
	}
	for _, kv := range gxfixLines(t, filepath.Join(out, "env.txt")) {
		name, _, _ := strings.Cut(kv, "=")
		if slices.Contains(dropped, name) {
			t.Errorf("child git env has %s", kv)
		}
	}
}

func TestGitCommandDisablesAutoGC(t *testing.T) {
	cmd := Command(context.Background(), "status", "--short")
	want := []string{Bin(), "-c", "gc.auto=0", "-c", "maintenance.auto=false", "-c", "core.hooksPath=/dev/null", "status", "--short"}
	if !slices.Equal(cmd.Args, want) {
		t.Fatalf("Args = %q, want %q", cmd.Args, want)
	}

	// The settings reach the git that Run, runExit and IsAncestor start.
	out := gxfixDumpGit(t)
	ctx := context.Background()
	dir := t.TempDir()
	for _, call := range []func() error{
		func() error { _, err := Run(ctx, dir, "gc"); return err },
		func() error { _, _, err := runExit(ctx, dir, "gc"); return err },
		func() error { _, err := IsAncestor(ctx, dir, "a", "b"); return err },
	} {
		if err := call(); err != nil {
			t.Fatal(err)
		}
		args := gxfixLines(t, filepath.Join(out, "args.txt"))
		if len(args) < 4 || !slices.Equal(args[:4], want[1:5]) {
			t.Errorf("git args = %q, want them to start with %q", args, want[1:5])
		}
	}
}
