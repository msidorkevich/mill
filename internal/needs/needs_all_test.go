package needs

import (
	"context"
	"errors"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

var (
	needsAllRepoA = store.Repo{Root: "/work/alpha"}
	needsAllRepoB = store.Repo{Root: "/work/beta"}
)

// needsAllStores opens one database three times: scoped to repository A, scoped to B, and
// unscoped. It returns fixtures for A and B and the unscoped store.
func needsAllStores(t *testing.T) (*fixture, *fixture, *store.Store) {
	t.Helper()
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "mill.db")
	fixed := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	open := func(r store.Repo) *store.Store {
		s, err := store.Open(ctx, path, store.Options{Now: func() time.Time { return fixed }, Repo: r})
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	a := &fixture{t: t, ctx: ctx, s: open(needsAllRepoA)}
	b := &fixture{t: t, ctx: ctx, s: open(needsAllRepoB)}
	return a, b, open(store.Repo{})
}

// needsAllKeys reduces items to "repo kind goal task" strings.
func needsAllKeys(items []Item) []string {
	out := []string{}
	for _, it := range items {
		out = append(out, it.Repo+" "+it.Kind+" "+it.GoalID+" "+it.TaskID)
	}
	return out
}

func TestNeedsAllTagsEachRepositoryItemsWithItsOptions(t *testing.T) {
	t.Parallel()
	a, b, all := needsAllStores(t)
	ga := a.goal([]string{"x"})
	a.status(ga+"/x", store.TaskVerified)
	gb := b.goal([]string{"y"}, []string{"z"})
	b.status(gb+"/y", store.TaskVerified)

	var asked []store.Repo
	items, err := ComputeAll(context.Background(), all, func(r store.Repo) (Options, error) {
		asked = append(asked, r)
		if r.Root == needsAllRepoB.Root {
			return Options{Base: "main", AutoPublish: true}, nil // no approve-task in B
		}
		return Options{Base: "main"}, nil
	})
	if err != nil {
		t.Fatalf("ComputeAll: %v", err)
	}
	if want := []store.Repo{needsAllRepoA, needsAllRepoB}; !reflect.DeepEqual(asked, want) {
		t.Errorf("optsFor called with %v, want %v", asked, want)
	}
	want := []string{
		"/work/alpha approve-task " + ga + " " + ga + "/x",
		"/work/beta run-goal " + gb + " ",
	}
	if got := needsAllKeys(items); !reflect.DeepEqual(got, want) {
		t.Errorf("items = %q, want %q", got, want)
	}
}

func TestNeedsAllSkipsRepositoryWhenOptionsSaySkip(t *testing.T) {
	t.Parallel()
	a, b, all := needsAllStores(t)
	a.goal([]string{"x"})
	gb := b.goal([]string{"y"})
	items, err := ComputeAll(context.Background(), all, func(r store.Repo) (Options, error) {
		if r.Root == needsAllRepoA.Root {
			return Options{}, ErrSkipRepo
		}
		return Options{Base: "main"}, nil
	})
	if err != nil {
		t.Fatalf("ComputeAll: %v", err)
	}
	if got, want := needsAllKeys(items), []string{"/work/beta run-goal " + gb + " "}; !reflect.DeepEqual(got, want) {
		t.Errorf("items = %q, want %q", got, want)
	}
}

func TestNeedsAllFailsOnOtherOptionsError(t *testing.T) {
	t.Parallel()
	a, _, all := needsAllStores(t)
	a.goal([]string{"x"})
	boom := errors.New("boom")
	if _, err := ComputeAll(context.Background(), all, func(store.Repo) (Options, error) {
		return Options{}, boom
	}); !errors.Is(err, boom) {
		t.Fatalf("ComputeAll error = %v, want boom", err)
	}
}

func TestNeedsAllComputeLeavesRepoEmpty(t *testing.T) {
	t.Parallel()
	a, _, _ := needsAllStores(t)
	a.goal([]string{"x"})
	items, err := Compute(context.Background(), a.s, Options{Base: "main"})
	if err != nil {
		t.Fatalf("Compute: %v", err)
	}
	if len(items) != 1 || items[0].Repo != "" {
		t.Errorf("items = %+v, want one item without a repo", items)
	}
}
