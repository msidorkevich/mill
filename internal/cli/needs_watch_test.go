package cli

import (
	"context"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/needs"
	"github.com/msidorkevich/mill/internal/store"
)

// cnwLine is the no-watch line of g1 in needsRepo when no pass was recorded.
const cnwLine = "g1     g1 — no keeper watch: merges and CI are not checked  ->  mill keep g1 --watch\n"

// cnwWatch records a watch of g1 held by this test process, so it is live, whose pass ended at
// end with passErr.
func cnwWatch(t *testing.T, root string, end time.Time, passErr string) {
	t.Helper()
	ctx := context.Background()
	s := openTestStore(t, root)
	c := store.Claimer{Owner: "needs-watch-test", PID: os.Getpid(), Executable: os.Args[0]}
	id, err := s.StartKeeperWatch(ctx, c, needsStateRoot(t, root), "g1", end)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.KeeperPassEnded(ctx, id, end, nil, passErr, time.Time{}); err != nil {
		t.Fatal(err)
	}
}

// cnwItems returns the no-watch items of mill needs --json.
func cnwItems(t *testing.T, root string, env Env) []needs.Item {
	t.Helper()
	r := runEnv(t, root, env, "needs", "--json")
	if r.code != ExitOK {
		t.Fatalf("needs --json: %+v", r)
	}
	var doc needsDocument
	if err := json.Unmarshal([]byte(r.stdout), &doc); err != nil {
		t.Fatalf("stdout is not one JSON document: %v\n%s", err, r.stdout)
	}
	var out []needs.Item
	for _, it := range doc.Items {
		if it.Kind == needs.KindNoWatch {
			out = append(out, it)
		}
	}
	return out
}

func TestNeedsWatchListsPublishedGoalWithoutWatch(t *testing.T) {
	t.Parallel()
	root := needsRepo(t) // g1/b is published; no watch
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || !strings.Contains(r.stdout, cnwLine) {
		t.Fatalf("needs lacks %q: %+v", cnwLine, r)
	}
	items := cnwItems(t, root, Env{})
	if len(items) != 1 || items[0].GoalID != "g1" || items[0].Command != "mill keep g1 --watch" || items[0].Key != "k" {
		t.Fatalf("no-watch items = %+v, want one for g1 with key k", items)
	}
}

func TestNeedsWatchOmitsGoalWithLiveWatch(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	cnwWatch(t, root, time.Now(), "")
	r := run(t, root, nil, "needs")
	if r.code != ExitOK || strings.Contains(r.stdout, "keeper") || strings.Contains(r.stdout, "mill keep") {
		t.Fatalf("needs lists a watched goal as unwatched: %+v", r)
	}
	if items := cnwItems(t, root, Env{}); len(items) != 0 {
		t.Fatalf("no-watch items = %+v, want none", items)
	}
}

func TestNeedsWatchShowsErrorOfFailedPass(t *testing.T) {
	t.Parallel()
	root := needsRepo(t)
	end := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	cnwWatch(t, root, end, "fetch origin: no route to host")
	env := Env{Now: func() time.Time { return end.Add(3 * time.Minute) }}
	r := runEnv(t, root, env, "needs")
	want := "g1     g1 — keeper pass failed; last pass 3 minutes ago (reason: fetch origin: no route to host)  ->  mill keep g1 --watch\n"
	if r.code != ExitOK || !strings.Contains(r.stdout, want) {
		t.Fatalf("needs lacks %q: %+v", want, r)
	}
	items := cnwItems(t, root, env)
	if len(items) != 1 || items[0].Reason != "fetch origin: no route to host" {
		t.Fatalf("no-watch items = %+v, want one with the pass error as reason", items)
	}
}
