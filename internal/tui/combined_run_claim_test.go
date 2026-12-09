package tui

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/plan"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/taskspec"
)

// rpcArgs are the arguments of a `mill run g81` process.
var rpcArgs = []string{"/x/mill", "run", "g81"}

// rpcStore is a temporary store with goals g1 (tasks a, b, c) and g2 (task d), whose clock
// reads now and whose process lookup reports this test process as `/x/mill run g81`, so
// claims are checked for liveness as inside `mill run g81`.
func rpcStore(t *testing.T, now time.Time) *store.Store {
	t.Helper()
	ctx := context.Background()
	s, err := store.Open(ctx, filepath.Join(t.TempDir(), "mill.db"), store.Options{
		Now: func() time.Time { return now },
		ProcessCommands: func(pids []int) (map[int]string, error) {
			cmds := map[int]string{}
			for _, pid := range pids {
				if pid == os.Getpid() {
					cmds[pid] = "/x/mill run g81"
				}
			}
			return cmds, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	for _, p := range []plan.Plan{
		{Goal: "Combined", Tasks: []taskspec.Spec{spec("a"), spec("b"), spec("c")}},
		{Goal: "Other", Tasks: []taskspec.Spec{spec("d")}},
	} {
		g, err := s.CreateGoal(ctx, p.Goal, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := s.ApproveGoal(ctx, g.ID, p); err != nil {
			t.Fatal(err)
		}
	}
	return s
}

func TestRunProcessClaimCombinedRowShowsRunningProbe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s := rpcStore(t, clock)
	keep := store.NewClaimerFor("keep", rpcArgs)
	for _, id := range []string{"g1/a", "g1/b", "g1/c"} {
		if err := s.ClaimTasks(ctx, keep, []string{id}); err != nil {
			t.Fatal(err)
		}
		if err := s.SetClaimActivity(ctx, keep, id, "keep: combined check"); err != nil {
			t.Fatal(err)
		}
	}
	tcrStart(t, s, t.TempDir(), clock.Add(-5*time.Minute), 2, clock.Add(-90*time.Second))

	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if c := claims["g1/a"]; c.Command != "run" || c.Activity != "keep: combined check" {
		t.Fatalf("live claim on g1/a = %+v, want one by mill run with activity keep: combined check; claims = %+v", c, claims)
	}
	c, err := readCombined(ctx, s, claims)
	if err != nil {
		t.Fatal(err)
	}
	if !c.Running || c.Probe != 2 || c.Branches != 3 {
		t.Fatalf("readCombined = %+v, want the check running probe 2 over 3 branches", c)
	}

	m := tcrModel(t, s, clock)
	row := tcrRow(m)
	for _, want := range []string{"3 branches", "probe 2", "1m30s"} {
		if !strings.Contains(row, want) {
			t.Errorf("combined row = %q, want %q in it:\n%s", row, want, screen(m))
		}
	}
}
