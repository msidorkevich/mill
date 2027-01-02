package cli

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/msidorkevich/mill/internal/agentcmd"
	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/scheduler"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

func TestRunKeeperPassPublishesAnApprovedTaskThroughAGateCommand(t *testing.T) {
	t.Parallel()
	root := keepRepo(t, "true")
	paths := project.PathsAt(root)
	cfg, err := config.Load(paths.Config)
	if err != nil {
		t.Fatal(err)
	}
	s := openTestStore(t, root)
	ctx := testenv.HangContext(t)
	// g2/a is approved and its head has not passed a gate.
	n, err := s.MaxAttemptN(ctx, "g2/a")
	if err != nil {
		t.Fatal(err)
	}
	if err := s.ApproveTask(ctx, "g2/a", n); err != nil {
		t.Fatal(err)
	}
	if err := s.SetBranchGate(ctx, "g2/a", ""); err != nil {
		t.Fatal(err)
	}
	out := &syncBuffer{}
	env := Env{Stdout: out, Stderr: out, Dir: root, liveConfig: func() config.Config { return cfg }}
	step := &runKeeperStep{env: env, s: s, cfg: cfg, paths: paths, claimer: store.NewClaimer("run-sync")}
	if err := step.start(scheduler.NewAgentSlots(cfg.MaxParallel), agentcmd.NewDesk()); err != nil {
		t.Fatal(err)
	}
	chRunGateQueue(t, ctx, s, cfg, paths)
	step.checkPass(ctx)

	if st, _ := statusOf(t, s, "g2/a"); st != store.TaskPublished {
		t.Fatalf("g2/a is %s, want it published\n%s", st, out)
	}
	c, ok, err := s.LatestEndedCommand(context.Background(), store.CommandGate, "g2/a")
	if err != nil || !ok {
		t.Fatalf("no gate command of g2/a ended (%v): its publish gate ran outside the queue\n%s", err, out)
	}
	var in gatecmd.Input
	if err := json.Unmarshal(c.Input, &in); err != nil {
		t.Fatal(err)
	}
	if in.Label != "g2/a publish gate" || c.State != store.CommandDone {
		t.Errorf("gate command = %q, %s; want the publish gate done", in.Label, c.State)
	}
}
