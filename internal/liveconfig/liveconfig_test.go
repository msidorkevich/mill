package liveconfig

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
)

type fakeFile struct {
	mu   sync.Mutex
	mod  time.Time
	size int64
	cfg  config.Config
	err  error
	load int
}

type info struct {
	os.FileInfo
	mod  time.Time
	size int64
}

func (i info) ModTime() time.Time { return i.mod }
func (i info) Size() int64        { return i.size }

func (f *fakeFile) stat(string) (os.FileInfo, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return info{mod: f.mod, size: f.size}, nil
}

func (f *fakeFile) loadFn(string) (config.Config, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.load++
	return f.cfg, f.err
}

func (f *fakeFile) set(mod int64, size int64, cfg config.Config, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mod, f.size, f.cfg, f.err = time.Unix(mod, 0), size, cfg, err
}

func setup(t *testing.T) (*fakeFile, *Reloader, *strings.Builder, config.Config) {
	t.Helper()
	base := config.Config{BaseBranch: "main", Remote: "origin", MaxParallel: 2}
	f := &fakeFile{}
	f.set(1, 10, base, nil)
	var w strings.Builder
	return f, New("config.toml", f.loadFn, base, f.stat, &w), &w, base
}

func TestReloaderUnchangedFileIsNotReloaded(t *testing.T) {
	f, r, w, _ := setup(t)
	for i := 0; i < 5; i++ {
		if _, keys := r.Current(); len(keys) != 0 {
			t.Fatalf("keys = %v", keys)
		}
	}
	if f.load != 0 || w.Len() != 0 {
		t.Fatalf("loads = %d, warnings = %q", f.load, w.String())
	}
}

func TestReloaderChangedBudgetReturnsNewValue(t *testing.T) {
	for _, c := range []struct {
		name      string
		mod, size int64
	}{{"mtime", 2, 10}, {"size", 1, 11}} {
		t.Run(c.name, func(t *testing.T) {
			f, r, _, base := setup(t)
			next := base
			next.Budget.Task.USD = 12
			next.MaxParallel = 3
			f.set(c.mod, c.size, next, nil)
			got, keys := r.Current()
			if got.Budget.Task.USD != 12 || got.MaxParallel != 3 {
				t.Fatalf("config not reloaded: %+v", got.Budget.Task)
			}
			if !slices.Contains(keys, "budget.task") || !slices.Contains(keys, "max_parallel") {
				t.Fatalf("keys = %v", keys)
			}
			if _, keys := r.Current(); len(keys) != 0 || f.load != 1 {
				t.Fatalf("second call: keys %v, loads %d", keys, f.load)
			}
		})
	}
}

func TestReloaderBrokenFileKeepsOldConfigAndWarnsOncePerChange(t *testing.T) {
	f, r, w, base := setup(t)
	f.set(2, 10, config.Config{}, errors.New("bad toml"))
	for i := 0; i < 20; i++ {
		got, _ := r.Current()
		if got.MaxParallel != base.MaxParallel {
			t.Fatalf("config replaced: %+v", got)
		}
	}
	want := "config: .mill/config.toml failed to load, keeping the previous config: bad toml\n"
	if w.String() != want {
		t.Fatalf("warnings = %q", w.String())
	}
	f.set(3, 10, config.Config{}, errors.New("worse toml"))
	r.Current()
	r.Current()
	if n := strings.Count(w.String(), "\n"); n != 2 {
		t.Fatalf("want 2 warning lines, got %q", w.String())
	}
}

func TestReloaderFixedKeyChangeKeepsOldValueAndWritesOneLine(t *testing.T) {
	f, r, w, base := setup(t)
	next := base
	next.BaseBranch = "trunk"
	next.Budget.Task.USD = 7
	f.set(2, 10, next, nil)
	got, keys := r.Current()
	r.Current()
	if got.BaseBranch != "main" || got.Budget.Task.USD != 7 {
		t.Fatalf("got base %q budget %v", got.BaseBranch, got.Budget.Task.USD)
	}
	if slices.Contains(keys, "base_branch") {
		t.Fatalf("fixed key reported live: %v", keys)
	}
	want := "config: base_branch change only after mill restarts; keeping the old values\n"
	if w.String() != want {
		t.Fatalf("warning = %q", w.String())
	}
}

func TestReloaderConcurrentCalls(t *testing.T) {
	f, r, _, base := setup(t)
	next := base
	next.MaxParallel = 5
	f.set(2, 10, next, nil)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				if got, _ := r.Current(); got.MaxParallel != 5 && got.MaxParallel != 2 {
					t.Errorf("max_parallel = %d", got.MaxParallel)
				}
			}
		}()
	}
	wg.Wait()
	if f.load != 1 {
		t.Fatalf("loads = %d", f.load)
	}
}

func TestUnknownKeysReportsLastLoadFailure(t *testing.T) {
	f, r, w, base := setup(t)
	unknown := fmt.Errorf("%w: zzz", config.ErrUnknownKeys)
	f.set(2, 11, base, unknown)
	r.Current()
	if err := r.UnknownKeys(); !errors.Is(err, config.ErrUnknownKeys) {
		t.Fatalf("UnknownKeys = %v, want the unknown keys error", err)
	}
	f.set(3, 12, base, nil)
	r.Current()
	if err := r.UnknownKeys(); err != nil {
		t.Fatalf("UnknownKeys after a good reload = %v, want nil", err)
	}
	f.set(4, 13, base, errors.New("budget.task: must be positive"))
	r.Current()
	if err := r.UnknownKeys(); err != nil {
		t.Fatalf("UnknownKeys after an invalid value = %v, want nil", err)
	}
	if !strings.Contains(w.String(), "keeping the previous config: budget.task") {
		t.Fatalf("invalid value not warned: %q", w.String())
	}
}
