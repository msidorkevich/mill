package tui

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
)

func TestAutoWatchStartsWithAutoOrigin(t *testing.T) {
	t.Parallel()
	fx := tawSetup(t)
	storetest.SetStatus(t, fx.s, "g1/a", store.TaskPublished)
	fx.open(t)
	fx.wantStarts(t, 1)
	if c := fx.starts()[0]; c.Origin != store.OpOriginAuto {
		t.Errorf("auto watch origin = %q, want %q", c.Origin, store.OpOriginAuto)
	}
}

func TestDashboardRunStartsWithDashboardOrigin(t *testing.T) {
	t.Parallel()
	m, f := newModel(t, seed(t))
	press(m, "R")
	got := detachedStarts(f)
	if len(got) != 1 || got[0].Origin != store.OpOriginDashboard {
		t.Errorf("detached starts = %+v, want one with origin %q", got, store.OpOriginDashboard)
	}
}

// originLines returns the MILL_ORIGIN entries of an `env` listing.
func originLines(env string) []string {
	return slices.DeleteFunc(strings.Split(env, "\n"), func(l string) bool {
		return !strings.HasPrefix(l, store.OpOriginEnv+"=")
	})
}

func TestExecRunnerSetsDashboardOrigin(t *testing.T) {
	exe, err := exec.LookPath("env")
	if err != nil {
		t.Skip("no env binary")
	}
	t.Setenv(store.OpOriginEnv, store.OpOriginCLI) // an inherited value is replaced
	r := &ExecRunner{Exe: exe, Dir: t.TempDir()}
	check := func(method, env, origin string) {
		t.Helper()
		want := []string{store.OpOriginEnv + "=" + origin}
		if got := originLines(env); !slices.Equal(got, want) {
			t.Errorf("%s: the command saw %q, want %q", method, got, want)
		}
	}

	out, stderr, code, err := r.Capture(context.Background(), "", nil)
	if err != nil || code != 0 {
		t.Fatalf("Capture: code %d, %v: %s", code, err, stderr)
	}
	check("Capture", out, store.OpOriginDashboard)

	var started strings.Builder
	p, err := r.Start("", nil, &started)
	if err != nil {
		t.Fatal(err)
	}
	if code, err := p.Wait(); err != nil || code != 0 {
		t.Fatalf("Start: code %d, %v", code, err)
	}
	check("Start", started.String(), store.OpOriginDashboard)

	// A detached command is not waited on, so poll its log until the origin, which setOrigin
	// appends after the inherited variables, shows up.
	logPath := filepath.Join(t.TempDir(), "detached.log")
	if _, err := r.StartDetached("", nil, logPath, store.OpOriginAuto); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		b, err := os.ReadFile(logPath)
		if err != nil {
			t.Fatal(err)
		}
		if s := string(b); strings.Contains(s, store.OpOriginEnv+"="+store.OpOriginAuto+"\n") {
			check("StartDetached", s, store.OpOriginAuto)
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the log never got the origin; it has:\n%s", b)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
