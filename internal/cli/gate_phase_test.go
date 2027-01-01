package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
)

func TestGatePhaseInWatchAndGoalGraphFollowsTheGateCommand(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root, at := stageRepo(t, store.PhaseGateWait)
	s := wrdStore(t, root)
	// want checks that both commands show phase, and detail in the watch, and that neither
	// changed the stored phase.
	want := func(phase, detail string) {
		t.Helper()
		r := run(t, root, nil, "goal", "graph", "g1")
		if r.code != ExitOK || !strings.Contains(r.stdout, "running ("+phase+")") {
			t.Errorf("goal graph lacks phase %q: %+v", phase, r)
		}
		var b strings.Builder
		if err := renderWatch(ctx, &b, project.PathsAt(root), config.Default(), s, "", at); err != nil {
			t.Fatal(err)
		}
		// The table's columns are two spaces or more apart.
		row := ""
		for _, l := range strings.Split(b.String(), "\n") {
			if strings.HasPrefix(l, "g1/a") && strings.Contains(l, "  #1") {
				row = l
			}
		}
		if !strings.Contains(row, "  "+phase+"  ") || !strings.HasSuffix(row, "  "+detail) {
			t.Errorf("watch row %q lacks stage %q with detail %q:\n%s", row, phase, detail, b.String())
		}
		tk, err := s.GetTask(ctx, "g1/a")
		if err != nil {
			t.Fatal(err)
		}
		if tk.Phase != store.PhaseGateWait {
			t.Errorf("stored phase = %q, want it left at %q", tk.Phase, store.PhaseGateWait)
		}
	}

	want(store.PhaseGateWait, "-") // nothing queued yet
	if _, _, err := s.QueueCommand(ctx, store.QueueSpec{Kind: store.CommandGate, TaskID: "g1/a"}, at); err != nil {
		t.Fatal(err)
	}
	want(store.PhaseGateWait, "-")
	if _, ok, err := s.ClaimCommand(ctx, store.NewClaimer("run"), at, store.ClaimFilter{Kinds: []string{store.CommandGate}}); err != nil || !ok {
		t.Fatalf("claim the gate command: %v, %v", ok, err)
	}
	want(store.PhaseGate, "(no gate log yet)")
}
