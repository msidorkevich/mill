package cli

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

// needsStateRoot is the repository root mill records state under for the repository at dir.
func needsStateRoot(t *testing.T, dir string) string {
	t.Helper()
	paths, err := project.FindContext(context.Background(), dir)
	if err != nil {
		t.Fatalf("find the project of %s: %v", dir, err)
	}
	return paths.Root
}

// setGitHubRemote points origin of root at a GitHub URL (no fetch is made).
func setGitHubRemote(t *testing.T, root string) {
	t.Helper()
	if strings.Contains(gitC(t, root, "remote"), "origin") {
		gitC(t, root, "remote", "set-url", "origin", "git@github.com:o/r.git")
		return
	}
	gitC(t, root, "remote", "add", "origin", "https://github.com/o/r.git")
}

func TestNeedsListsRunningTaskWithoutLiveClaimAsStuck(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "")
	// A live process (this one) claims g1/a and runs it: it is being worked on, not stuck.
	ctx := context.Background()
	s := openTestStore(t, root)
	c := store.Claimer{Owner: "needs-state-test", PID: os.Getpid(), Executable: os.Args[0]}
	if err := s.ClaimTasks(ctx, c, []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	setStatus(t, root, "g1/a", store.TaskRunning)
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || strings.Contains(r.stdout, "stuck") {
		t.Fatalf("needs lists a claimed task as stuck: %+v", r)
	}

	// The claim is gone: nothing works on the running g1/a.
	if err := s.ReleaseClaims(ctx, c, []string{"g1/a"}); err != nil {
		t.Fatal(err)
	}
	r = run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.Contains(r.stdout, "g1/a no PR yet — stuck: no run is working on it  ->  mill run g1\n") {
		t.Fatalf("needs does not list g1/a as stuck:\n%s", r.stdout)
	}
}

func TestNeedsListsStaleMergeCheckWithItsAge(t *testing.T) {
	t.Parallel()
	root := needsRepo(t) // g1/b has PR #514 open
	checked := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	s := openTestStore(t, root)
	if err := s.RecordMergeCheck(context.Background(), needsStateRoot(t, root), checked); err != nil {
		t.Fatal(err)
	}
	// A watched goal: without a watch the no-watch item stands in for the stale check.
	cnwWatch(t, root, checked, "")
	at := func(d time.Duration) Env { return Env{Now: func() time.Time { return checked.Add(d) }} }

	r := runEnv(t, root, at(10*time.Minute), "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	if !strings.Contains(r.stdout, "g1     g1 — merges last checked 10 minutes ago  ->  mill run g1\n") {
		t.Errorf("needs lacks the stale merge check:\n%s", r.stdout)
	}

	r = runEnv(t, root, at(time.Minute), "needs")
	if r.code != ExitOK || strings.Contains(r.stdout, "merges last checked") || strings.Contains(r.stdout, "merges never checked") {
		t.Errorf("needs lists a merge check made a minute ago as stale: %+v", r)
	}
}

func TestNeedsListsStoredNotesPRWithGitHubAction(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	setGitHubRemote(t, root)
	s := openTestStore(t, root)
	prs := []store.NotesPR{{Number: 77, Branch: "progress/notes", URL: "https://github.com/o/r/pull/77", Title: "Progress notes"}}
	if err := s.SetNotesPRs(context.Background(), needsStateRoot(t, root), prs, time.Now()); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "needs")
	if r.code != ExitOK {
		t.Fatalf("needs: %+v", r)
	}
	for _, want := range []string{
		"       notes PR #77 — merge when ready  ->  merge #77 on GitHub\n",
		"g1     g1/b #514 ci-green — review and merge  ->  merge #514 on GitHub\n",
	} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("needs lacks %q:\n%s", want, r.stdout)
		}
	}
	for _, line := range strings.Split(r.stdout, "\n") {
		if strings.HasSuffix(strings.TrimSpace(line), "-> mill sync") {
			t.Errorf("line %q points at mill sync", line)
		}
	}
}

func TestForgeOfURLNamesForgeByHost(t *testing.T) {
	t.Parallel()
	for url, want := range map[string]string{
		"https://github.com/o/r.git":                  "GitHub",
		"git@github.com:o/r.git":                      "GitHub",
		"ssh://git@github.com/o/r.git":                "GitHub",
		"https://bitbucket.org/o/r.git":               "Bitbucket",
		"git@bitbucket.org:o/r.git":                   "Bitbucket",
		"ssh://git@bitbucket.corp.example:7999/r.git": "Bitbucket",
		"https://gitlab.com/o/r.git":                  "",
		"/tmp/origin.git":                             "",
	} {
		if got := forgeOfURL(url); got != want {
			t.Errorf("forgeOfURL(%q) = %q, want %q", url, got, want)
		}
	}
}
