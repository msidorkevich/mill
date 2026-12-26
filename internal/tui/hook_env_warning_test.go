package tui

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
)

// hookEnvWarnEnv is a fake environment: the names that are missing per repository root, an
// error to fail with, and the roots asked.
type hookEnvWarnEnv struct {
	mu      sync.Mutex
	missing map[string][]string
	err     error
	asked   map[string]int
}

func (e *hookEnvWarnEnv) check(root string) ([]string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.asked == nil {
		e.asked = map[string]int{}
	}
	e.asked[root]++
	return e.missing[root], e.err
}

func (e *hookEnvWarnEnv) set(missing map[string][]string, err error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.missing, e.err = missing, err
}

func (e *hookEnvWarnEnv) askedCount(root string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.asked[root]
}

func hookEnvWarnModel(t *testing.T, env *hookEnvWarnEnv) (*Model, Options) {
	t.Helper()
	opts := dashOptions(t, seed(t))
	opts.MissingHookEnv = env.check
	return dashModel(t, opts, 400), opts
}

// hookEnvWarnRepoStore opens the seed store's database scoped to another repository.
func hookEnvWarnRepoStore(t *testing.T, dbDir, root string) *store.Store {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(dbDir, "mill.db"), store.Options{
		Now:  func() time.Time { return clock },
		Repo: store.Repo{Root: root},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

const hookEnvWarnText = "which this dashboard's environment does not set: runs started from this dashboard will fail; restart mill tui from a shell where it is set"

func TestHookEnvWarnShowsMissingNameAtStart(t *testing.T) {
	t.Parallel()
	env := &hookEnvWarnEnv{}
	opts := dashOptions(t, seed(t))
	env.set(map[string][]string{opts.Paths.Root: {"GITHUB_TOKEN"}}, nil)
	opts.MissingHookEnv = env.check
	got := screen(dashModel(t, opts, 400))
	for _, want := range []string{"hook_env names GITHUB_TOKEN (" + opts.Paths.Root + ")", hookEnvWarnText} {
		if !strings.Contains(got, want) {
			t.Errorf("the header lacks %q:\n%s", want, got)
		}
	}
}

func TestHookEnvWarnListsSeveralNames(t *testing.T) {
	t.Parallel()
	env := &hookEnvWarnEnv{}
	opts := dashOptions(t, seed(t))
	env.set(map[string][]string{opts.Paths.Root: {"A_TOKEN", "B_TOKEN"}}, nil)
	opts.MissingHookEnv = env.check
	if got := screen(dashModel(t, opts, 400)); !strings.Contains(got, "hook_env names A_TOKEN, B_TOKEN (") {
		t.Errorf("the header lacks both names:\n%s", got)
	}
}

func TestHookEnvWarnClearsWhenSetBeforeTheNextFullRead(t *testing.T) {
	t.Parallel()
	env := &hookEnvWarnEnv{}
	opts := dashOptions(t, seed(t))
	env.set(map[string][]string{opts.Paths.Root: {"GITHUB_TOKEN"}}, nil)
	opts.MissingHookEnv = env.check
	m := dashModel(t, opts, 400)
	if !strings.Contains(screen(m), "GITHUB_TOKEN") {
		t.Fatalf("no warning at start:\n%s", screen(m))
	}
	env.set(nil, nil)
	// A store write moves the change token, so the next tick reads in full.
	if _, err := opts.Store.(*store.Store).CreateGoal(context.Background(), "Another", nil); err != nil {
		t.Fatal(err)
	}
	asyncTick(m, clock.Add(time.Minute))
	if got := screen(m); strings.Contains(got, "hook_env") {
		t.Errorf("the warning stays after the name is set:\n%s", got)
	}
}

func TestHookEnvWarnShowsCheckError(t *testing.T) {
	t.Parallel()
	env := &hookEnvWarnEnv{}
	env.set(nil, errors.New("config unreadable"))
	m, _ := hookEnvWarnModel(t, env)
	got := screen(m)
	if want := "✗ checking hook_env failed: config unreadable"; !strings.Contains(got, want) {
		t.Errorf("the header lacks %q:\n%s", want, got)
	}
	if strings.Contains(got, "does not set") {
		t.Errorf("an error is shown as a missing name:\n%s", got)
	}
}

func TestHookEnvWarnShowsNothingWhenNothingIsMissing(t *testing.T) {
	t.Parallel()
	env := &hookEnvWarnEnv{}
	m, _ := hookEnvWarnModel(t, env)
	if got := screen(m); strings.Contains(got, "hook_env") {
		t.Errorf("a warning shows with nothing missing:\n%s", got)
	}
}

func TestHookEnvWarnChecksNothingWithoutTheFunc(t *testing.T) {
	t.Parallel()
	got := screen(dashModel(t, dashOptions(t, seed(t)), 400))
	if strings.Contains(got, "hook_env") {
		t.Errorf("a warning shows without a check:\n%s", got)
	}
}

func TestHookEnvWarnChecksEveryRepositoryOfTheGoalsShown(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	base := hookEnvWarnRepoStore(t, dir, "")
	other := hookEnvWarnRepoStore(t, dir, "/other/repo")
	if _, err := other.CreateGoal(context.Background(), "Elsewhere", nil); err != nil {
		t.Fatal(err)
	}
	env := &hookEnvWarnEnv{}
	env.set(map[string][]string{"/other/repo": {"OTHER_TOKEN"}}, nil)
	opts := dashOptions(t, base)
	opts.MissingHookEnv = env.check
	got := screen(dashModel(t, opts, 400))
	if want := "hook_env names OTHER_TOKEN (/other/repo)"; !strings.Contains(got, want) {
		t.Errorf("the header lacks %q:\n%s", want, got)
	}
	if env.askedCount(opts.Paths.Root) == 0 {
		t.Errorf("the start repository %s was not checked", opts.Paths.Root)
	}
}

func TestHookEnvWarnAndStaleBinaryShowTogether(t *testing.T) {
	t.Parallel()
	env := &hookEnvWarnEnv{}
	opts := dashOptions(t, seed(t))
	env.set(map[string][]string{opts.Paths.Root: {"GITHUB_TOKEN"}}, nil)
	opts.MissingHookEnv = env.check
	opts.BinaryStale = func() (bool, error) { return true, nil }
	got := screen(dashModel(t, opts, 600))
	i, j := strings.Index(got, "hook_env names"), strings.Index(got, staleBinaryText)
	if i < 0 || j < 0 || i > j || !strings.Contains(got[i:j], "; ") {
		t.Errorf("the header lacks the hook_env warning, then '; ', then the stale binary line:\n%s", got)
	}
}
