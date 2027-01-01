package wtsave

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskspec"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestMain(m *testing.M) {
	if err := testenv.DisableGitMaintenance(); err != nil {
		panic(err)
	}
	storetest.UseTemplate()
	os.Exit(m.Run())
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-c", "user.name=T", "-c", "user.email=t@example.com", "-c", "commit.gpgsign=false"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append(gitFreeEnv(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

// newRepo creates a git repo with one commit holding a.txt and a .gitignore of *.log.
func newRepo(t *testing.T) (dir, head string) {
	t.Helper()
	dir = t.TempDir()
	git(t, dir, "init", "-q", "-b", "main")
	write(t, filepath.Join(dir, "a.txt"), "one\n")
	write(t, filepath.Join(dir, ".gitignore"), "*.log\n")
	git(t, dir, "add", "-A")
	git(t, dir, "commit", "-q", "-m", "init")
	return dir, git(t, dir, "rev-parse", "HEAD")
}

func newStore(t *testing.T) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	spec := taskspec.Spec{ID: "t1", Title: "T1", Kind: "implement", Spec: "do it",
		Acceptance: []string{"works"}, Checks: []string{"go test ./..."}, Owns: []string{"a.go"}, Size: "M"}
	if err := s.CreateTask(ctx, spec); err != nil {
		t.Fatal(err)
	}
	return s
}

func startAttempt(t *testing.T, s *store.Store, n int, role string) {
	t.Helper()
	if _, err := s.StartAttempt(context.Background(), "t1", n, role); err != nil {
		t.Fatal(err)
	}
}

func savedEvents(t *testing.T, s *store.Store) []store.WorktreeSavedData {
	t.Helper()
	events, err := s.TaskEvents(context.Background(), "t1")
	if err != nil {
		t.Fatal(err)
	}
	var out []store.WorktreeSavedData
	for _, e := range events {
		if e.Kind != EventKind {
			continue
		}
		var d store.WorktreeSavedData
		if err := json.Unmarshal(e.Data, &d); err != nil {
			t.Fatal(err)
		}
		out = append(out, d)
	}
	return out
}

func assertCleanAt(t *testing.T, dir, head string) {
	t.Helper()
	if st := git(t, dir, "status", "--porcelain"); st != "" {
		t.Fatalf("worktree not clean after Save:\n%s", st)
	}
	if got := git(t, dir, "rev-parse", "HEAD"); got != head {
		t.Fatalf("HEAD = %s, want %s", got, head)
	}
}

func TestSaveWritesAnApplicablePatchAndResetsTheWorktree(t *testing.T) {
	t.Parallel()
	dir, head := newRepo(t)
	s := newStore(t)
	startAttempt(t, s, 1, store.RoleImplementer)
	startAttempt(t, s, 2, store.RoleImplementer)
	runs := t.TempDir()
	write(t, filepath.Join(dir, "a.txt"), "two\n")
	write(t, filepath.Join(dir, "new.txt"), "new\n")
	write(t, filepath.Join(dir, "build.log"), "ignored\n")
	git(t, dir, "add", "a.txt") // a staged change must survive in the patch too

	got, err := Save(context.Background(), s, runs, "t1", dir, head, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(runs, "t1", "a2", "uncommitted-1.patch")
	if !got.Saved || got.Patch != want || got.Aborted != "" {
		t.Fatalf("Save = %+v, want saved to %s", got, want)
	}
	if strings.Join(got.Files, ",") != "a.txt,new.txt" {
		t.Fatalf("Files = %v, want [a.txt new.txt]", got.Files)
	}
	if _, err := os.Stat(filepath.Join(dir, "build.log")); err != nil {
		t.Fatalf("ignored file was touched: %v", err)
	}
	if err := os.Remove(filepath.Join(dir, "build.log")); err != nil {
		t.Fatal(err)
	}
	assertCleanAt(t, dir, head)
	git(t, dir, "apply", "--check", want)
	git(t, dir, "apply", want)
	if b, _ := os.ReadFile(filepath.Join(dir, "new.txt")); string(b) != "new\n" {
		t.Fatalf("new.txt after apply = %q", b)
	}
}

func TestSaveUsesTheNextFreePatchNumberAndAttemptZero(t *testing.T) {
	t.Parallel()
	dir, head := newRepo(t)
	s := newStore(t)
	runs := t.TempDir()
	for k := 1; k <= 2; k++ {
		write(t, filepath.Join(dir, "a.txt"), "change\n")
		got, err := Save(context.Background(), s, runs, "t1", dir, "", "preflight")
		if err != nil {
			t.Fatal(err)
		}
		want := filepath.Join(runs, "t1", "a0", "uncommitted-"+string(rune('0'+k))+".patch")
		if got.Patch != want {
			t.Fatalf("save %d: Patch = %s, want %s", k, got.Patch, want)
		}
		assertCleanAt(t, dir, head)
	}
}

func TestSaveAbortsAMergeStoppedOnAConflict(t *testing.T) {
	t.Parallel()
	dir, _ := newRepo(t)
	s := newStore(t)
	startAttempt(t, s, 1, store.RoleImplementer)
	git(t, dir, "checkout", "-q", "-b", "other")
	write(t, filepath.Join(dir, "a.txt"), "other\n")
	git(t, dir, "commit", "-q", "-am", "other")
	git(t, dir, "checkout", "-q", "main")
	write(t, filepath.Join(dir, "a.txt"), "main\n")
	git(t, dir, "commit", "-q", "-am", "main")
	head := git(t, dir, "rev-parse", "HEAD")
	cmd := exec.Command("git", "-c", "user.name=T", "-c", "user.email=t@example.com", "merge", "other")
	cmd.Dir = dir
	cmd.Env = append(gitFreeEnv(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_NOSYSTEM=1")
	if err := cmd.Run(); err == nil {
		t.Fatal("merge did not stop on a conflict")
	}

	got, err := Save(context.Background(), s, t.TempDir(), "t1", dir, head, "interrupted")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Saved || got.Aborted != "merge" {
		t.Fatalf("Save = %+v, want saved with Aborted merge", got)
	}
	for _, name := range []string{"MERGE_HEAD", "AUTO_MERGE"} {
		if _, err := os.Stat(filepath.Join(dir, ".git", name)); !os.IsNotExist(err) {
			t.Fatalf("%s remains after Save (stat err %v)", name, err)
		}
	}
	assertCleanAt(t, dir, head)
	if ev := savedEvents(t, s); len(ev) != 1 || ev[0].Aborted != "merge" {
		t.Fatalf("events = %+v, want one with aborted merge", ev)
	}
}

func TestSaveOfACleanWorktreeChangesNothing(t *testing.T) {
	t.Parallel()
	dir, head := newRepo(t)
	s := newStore(t)
	runs := t.TempDir()
	write(t, filepath.Join(dir, "build.log"), "ignored\n")
	got, err := Save(context.Background(), s, runs, "t1", dir, head, "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if got.Saved {
		t.Fatalf("Save = %+v, want not saved", got)
	}
	if ev := savedEvents(t, s); len(ev) != 0 {
		t.Fatalf("events = %+v, want none", ev)
	}
	if entries, _ := os.ReadDir(runs); len(entries) != 0 {
		t.Fatalf("runs dir has %d entries, want none", len(entries))
	}
	if _, err := os.Stat(filepath.Join(dir, "build.log")); err != nil {
		t.Fatalf("ignored file was removed: %v", err)
	}
}

func TestSaveRecordsExactlyOneEvent(t *testing.T) {
	t.Parallel()
	dir, head := newRepo(t)
	s := newStore(t)
	startAttempt(t, s, 1, store.RoleImplementer)
	write(t, filepath.Join(dir, "new.txt"), "x\n")
	got, err := Save(context.Background(), s, t.TempDir(), "t1", dir, "", "stopped")
	if err != nil {
		t.Fatal(err)
	}
	ev := savedEvents(t, s)
	if len(ev) != 1 {
		t.Fatalf("events = %+v, want exactly one", ev)
	}
	d := ev[0]
	if d.Attempt != 1 || d.Reason != "stopped" || d.Patch != got.Patch || d.Head != head ||
		strings.Join(d.Files, ",") != "new.txt" {
		t.Fatalf("event = %+v, want attempt 1, reason stopped, patch %s, head %s, files [new.txt]", d, got.Patch, head)
	}
}

func TestSaveWithACancelledContextStillSavesAndResets(t *testing.T) {
	t.Parallel()
	dir, head := newRepo(t)
	s := newStore(t)
	write(t, filepath.Join(dir, "a.txt"), "two\n")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err := Save(ctx, s, t.TempDir(), "t1", dir, head, "interrupted")
	if err != nil {
		t.Fatal(err)
	}
	if !got.Saved {
		t.Fatalf("Save = %+v, want saved", got)
	}
	if _, err := os.Stat(got.Patch); err != nil {
		t.Fatal(err)
	}
	assertCleanAt(t, dir, head)
	if ev := savedEvents(t, s); len(ev) != 1 {
		t.Fatalf("events = %+v, want one", ev)
	}
}

func TestSaveDoesNotResetWhenThePatchCannotBeWritten(t *testing.T) {
	t.Parallel()
	dir, head := newRepo(t)
	s := newStore(t)
	runs := filepath.Join(t.TempDir(), "file")
	write(t, runs, "not a directory")
	write(t, filepath.Join(dir, "a.txt"), "two\n")
	if _, err := Save(context.Background(), s, runs, "t1", dir, head, "stopped"); err == nil {
		t.Fatal("Save succeeded with an unwritable runs directory")
	}
	if st := git(t, dir, "status", "--porcelain"); st == "" {
		t.Fatal("worktree was reset although the patch was not written")
	}
	if ev := savedEvents(t, s); len(ev) != 0 {
		t.Fatalf("events = %+v, want none", ev)
	}
}

func TestOfferedGivesThePatchToTheNextImplementerAttemptOnly(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, _ := newRepo(t)
	s := newStore(t)
	startAttempt(t, s, 1, store.RoleImplementer)
	write(t, filepath.Join(dir, "a.txt"), "two\n")
	saved, err := Save(ctx, s, t.TempDir(), "t1", dir, "", "stopped")
	if err != nil {
		t.Fatal(err)
	}

	patch, files, ok, err := Offered(ctx, s, "t1", 2)
	if err != nil || !ok || patch != saved.Patch || strings.Join(files, ",") != "a.txt" {
		t.Fatalf("Offered(2) = %q, %v, %v, %v; want %s", patch, files, ok, err, saved.Patch)
	}
	startAttempt(t, s, 2, store.RoleImplementer)
	if patch, _, ok, err := Offered(ctx, s, "t1", 3); err != nil || ok {
		t.Fatalf("Offered(3) = %q, %v, %v; want nothing after attempt 2", patch, ok, err)
	}
}

func TestOfferedIgnoresAMissingPatchFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	dir, _ := newRepo(t)
	s := newStore(t)
	startAttempt(t, s, 1, store.RoleImplementer)
	write(t, filepath.Join(dir, "a.txt"), "two\n")
	saved, err := Save(ctx, s, t.TempDir(), "t1", dir, "", "stopped")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(saved.Patch); err != nil {
		t.Fatal(err)
	}
	if patch, _, ok, err := Offered(ctx, s, "t1", 2); err != nil || ok {
		t.Fatalf("Offered = %q, %v, %v; want not ok and no error", patch, ok, err)
	}
}
