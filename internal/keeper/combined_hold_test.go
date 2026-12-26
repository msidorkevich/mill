package keeper

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/msidorkevich/mill/internal/gitx"
)

func latestEventData(t *testing.T, e *combinedEnv, kind string) (map[string]any, bool) {
	t.Helper()
	ev, ok, err := e.o.Store.LatestEvent(context.Background(), kind)
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return nil, false
	}
	var d map[string]any
	if err := json.Unmarshal(ev.Data, &d); err != nil {
		t.Fatal(err)
	}
	return d, true
}

func TestCombinedHoldDefersCheckBeforeItStarts(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	var fetches atomic.Int32
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		fetches.Add(1)
		return gitx.Fetch(ctx, dir, remote)
	}
	e.o.Hold = func() (string, bool) { return "remote unreachable", true }

	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	if res.Ran || res.Deferred != "remote unreachable" || len(res.Probes) != 0 {
		t.Fatalf("result = %+v, want a deferred check that did not run, reason %q", res, "remote unreachable")
	}
	if !strings.Contains(e.out.String(), "remote unreachable") {
		t.Fatalf("output lacks the hold reason:\n%s", e.out)
	}
	for _, kind := range []string{"combined-started", "combined-probe", "combined-stopped", "combined-checked"} {
		if _, ok := latestEventData(t, e, kind); ok {
			t.Fatalf("%s recorded for a check that never started", kind)
		}
	}
	if n := fetches.Load(); n != 0 {
		t.Fatalf("fetches = %d, want none while held", n)
	}
	e.assertNoThrowaway(t)
}

func TestCombinedHoldStopsCheckBeforeNextProbe(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	marker := filepath.Join(t.TempDir(), "held")
	// The first probe's gate is red and turns the host held; the check must not start another.
	e.o.Cfg.CheckCmd = "touch '" + marker + "'; exit 1"
	var fetches atomic.Int32
	e.o.Fetch = func(ctx context.Context, dir, remote string) error {
		fetches.Add(1)
		return gitx.Fetch(ctx, dir, remote)
	}
	e.o.Hold = func() (string, bool) {
		if _, err := os.Stat(marker); err == nil {
			return "dark wake", true
		}
		return "", false
	}

	res, err := Combined(context.Background(), e.o)
	if err != nil {
		t.Fatalf("Combined: %v\n%s", err, e.out)
	}
	if !res.Ran || res.Deferred != "dark wake" || res.Verdict != "" || res.Passed {
		t.Fatalf("result = %+v, want a started check stopped by the hold with no verdict\n%s", res, e.out)
	}
	if len(res.Probes) != 1 || strings.Contains(e.out.String(), "probe 2") {
		t.Fatalf("probes = %+v, want only probe 1\n%s", res.Probes, e.out)
	}
	if n := fetches.Load(); n != 0 {
		t.Fatalf("fetches = %d, want none while held", n)
	}
	if _, ok := latestEventData(t, e, "combined-started"); !ok {
		t.Fatal("no combined-started recorded for the check that started")
	}
	d, ok := latestEventData(t, e, "combined-stopped")
	if !ok || !strings.Contains(d["reason"].(string), "dark wake") {
		t.Fatalf("combined-stopped = %v (found %v), want a reason naming dark wake", d, ok)
	}
	if _, ok := latestEventData(t, e, "combined-checked"); ok {
		t.Fatal("combined-checked recorded for a stopped check")
	}
	e.assertNoThrowaway(t)
}

func TestCombinedHoldNilOrNotHeldRunsAsBefore(t *testing.T) {
	t.Parallel()
	for name, hold := range map[string]func() (string, bool){
		"nil":      nil,
		"not held": func() (string, bool) { return "", false },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			e := combinedSetup(t, "true", []string{"a", "b"}, nil)
			e.o.Hold = hold
			res, err := Combined(context.Background(), e.o)
			if err != nil {
				t.Fatalf("Combined: %v\n%s", err, e.out)
			}
			if !res.Ran || !res.Passed || res.Deferred != "" || res.Verdict != "green" {
				t.Fatalf("result = %+v, want a green check\n%s", res, e.out)
			}
			if _, ok := latestEventData(t, e, "combined-started"); !ok {
				t.Fatal("no combined-started recorded")
			}
			if _, ok := latestEventData(t, e, "combined-checked"); !ok {
				t.Fatal("no combined-checked recorded")
			}
		})
	}
}
