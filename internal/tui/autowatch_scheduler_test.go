package tui

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/runlock"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestAutoWatchCountsSchedulerAsCovering(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	paths := project.PathsAt(fx.root)
	if err := os.MkdirAll(filepath.Dir(paths.RunLock), 0o755); err != nil {
		t.Fatal(err)
	}
	// A scheduler (`mill run`) runs in the repository: it is its watcher, so nothing starts.
	lock, err := runlock.AcquireScoped(paths.RunLock, runlock.Scope{Goal: "g1"})
	if err != nil {
		t.Fatal(err)
	}
	fx.open(t)
	fx.tick(31 * time.Second)
	fx.tick(10 * time.Minute)
	fx.wantStarts(t, 0)
	// The scheduler ended: the auto watch starts as before.
	if err := lock.Release(); err != nil {
		t.Fatal(err)
	}
	fx.tick(31 * time.Second)
	fx.wantStarts(t, 1)
}

func TestAutoWatchIgnoresTaskScopedRunLock(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	paths := project.PathsAt(fx.root)
	if err := os.MkdirAll(filepath.Dir(paths.RunLock), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := runlock.AcquireScoped(paths.RunLock, runlock.Scope{Task: "g1/b"})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := lock.Release(); err != nil {
			t.Error(err)
		}
	})
	fx.open(t)
	fx.wantStarts(t, 1)
}
