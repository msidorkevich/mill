package restack

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/runner"
)

// A move judges the age of a left-behind index.lock by the injected clock: a lock that is
// fresh by the wall clock but an hour old by the move's clock is removed and the move goes on.
func TestRebaseClearsStaleIndexLockByInjectedClock(t *testing.T) {
	t.Parallel()
	e := restackEngSetup(t, runner.Script{}, true)
	onto := e.restackEngMoveMain(t, "other.txt", "other\n")

	gitDir := restackEngGit(t, e.wt, "rev-parse", "--absolute-git-dir")
	lock := filepath.Join(gitDir, "index.lock")
	if err := os.WriteFile(lock, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	made := time.Now()
	if err := os.Chtimes(lock, made, made); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int32
	e.o.Now = func() time.Time {
		calls.Add(1)
		return made.Add(time.Hour)
	}

	res := e.restackEngMove(t, onto)
	if res.Blocked || res.UpToDate {
		t.Fatalf("result = %+v, want the move to go through\n%s", res, e.out)
	}
	if _, err := os.Stat(lock); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("index.lock after the move: %v, want it removed", err)
	}
	if calls.Load() == 0 {
		t.Fatal("the injected clock was never read")
	}
}
