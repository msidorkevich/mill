package cli

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/cistatus"
	"github.com/msidorkevich/mill/internal/store"
)

// gsfCI records a ci-status event for id at sha abc and keeps the task status in step.
func gsfCI(t *testing.T, s *store.Store, id, state string, draft bool) {
	t.Helper()
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, cistatus.Event, "g1", id, map[string]any{"sha": "abc", "state": state,
		"draft": draft, "mergeable": "mergeable"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.SetCIStatus(ctx, id, "abc", state); err != nil {
		t.Fatal(err)
	}
}

func TestGoalShowForgeListsWaitingPRs(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "status = \"true\"")
	wavesTPublish(t, root, "g1/a", "main", "https://example.test/o/r/pull/1205")
	wavesTPublish(t, root, "g1/b", "main", "https://example.test/o/r/pull/1206")
	s := openTestStore(t, root)
	gsfCI(t, s, "g1/a", "pending", false)
	gsfCI(t, s, "g1/b", "success", true)

	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	for _, want := range []string{"Waiting on the forge\n", "#1205 waiting: CI running at abc\n", "#1206 waiting: still a draft\n"} {
		if !strings.Contains(r.stdout, want) {
			t.Errorf("goal show lacks %q:\n%s", want, r.stdout)
		}
	}
}

func TestGoalShowForgeDoesNotCallReadiedPRDraft(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "status = \"true\"")
	wavesTPublish(t, root, "g1/b", "main", "https://example.test/o/r/pull/1206")
	s := openTestStore(t, root)
	gsfCI(t, s, "g1/b", "success", true)
	if r := run(t, root, nil, "goal", "show", "g1"); !strings.Contains(r.stdout, "#1206 waiting: still a draft\n") {
		t.Fatalf("before marking ready: %+v", r)
	}
	if _, err := s.AppendEvent(context.Background(), "marked-ready", "g1", "g1/b", store.MarkedReadyData{Head: "abc"}); err != nil {
		t.Fatal(err)
	}
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || strings.Contains(r.stdout, "draft") {
		t.Errorf("a PR marked ready after its last CI status is shown as a draft: %+v", r)
	}
}

func TestGoalShowForgeListsRecentKeeperActionsNewestFirst(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "status = \"true\"")
	wavesTPublish(t, root, "g1/a", "main", "https://example.test/o/r/pull/1205")
	s := openTestStore(t, root)
	gsfCI(t, s, "g1/a", "pending", false)
	ctx := context.Background()
	if _, err := s.AppendEvent(ctx, "marked-ready", "g1", "g1/a", store.MarkedReadyData{Head: "1111111"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.AppendEvent(ctx, "ci-republished", "g1", "g1/a", store.CIRepublishedData{SHA: "2222222"}); err != nil {
		t.Fatal(err)
	}

	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK {
		t.Fatalf("goal show: %+v", r)
	}
	re := regexp.MustCompile(`(?m)^  \d{4}-\d\d-\d\d \d\d:\d\d:\d\dZ  republished a 2222222\n  \d{4}-\d\d-\d\d \d\d:\d\d:\d\dZ  marked-ready a 1111111\n`)
	if !re.MatchString(r.stdout) {
		t.Errorf("keeper actions are not listed newest first with times:\n%s", r.stdout)
	}
}

func TestGoalShowForgePrintsNothingWhenNothingWaits(t *testing.T) {
	t.Parallel()
	root := goalRepo(t, rebaseScript(`{"solo.txt": "s\n"}`), "status = \"true\"")
	r := run(t, root, nil, "goal", "show", "g1")
	if r.code != ExitOK || strings.Contains(r.stdout, "forge") || strings.Contains(r.stdout, "keeper actions") {
		t.Errorf("goal show with nothing waiting prints a forge section: %+v", r)
	}
}
