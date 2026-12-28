package cli

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/project"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// ldpRepo is rwRepo with a's check replaced by a script in dir: once a's worktree holds the
// resolution of its conflict with main (the keeper restacked it), the script says so in
// dir/started and waits for dir/landed. The fake resolver resolves that conflict.
func ldpRepo(t *testing.T, dir string) (root, bare string) {
	t.Helper()
	gate := filepath.Join(dir, "gate.sh")
	testenv.WriteExecutable(t, gate, []byte("#!/bin/sh\ncase \"$PWD\" in */g2/a)\n  if grep -q resolved w.txt; then\n"+
		"    touch "+testenv.Quote(filepath.Join(dir, "started"))+"\n"+
		"    { "+testenv.WaitForFileUntilGoneScript(dir, "landed")+"; } || exit 1\n  fi;;\nesac\ntest -f w.txt\n"))
	script := `{"tasks": {"g2/a": {
		"implementer": [{"output": {"summary": "s", "files_changed": [], "notes": ""}, "files": {"w.txt": "w\n"}}],
		"verifier": [{"output": {"verdict": "pass", "summary": "ok", "findings": []}},
			{"output": {"verdict": "pass", "summary": "ok", "findings": []}}],
		"resolver": [{"output": {"summary": "kept both", "resolved": ["w.txt"]}, "files": {"w.txt": "main w resolved\n"}}]}}}`
	root = goalRepo(t, script, "publish = \"auto\"\n")
	plan := strings.Replace(rwPlan, `"test -f w.txt"`, `"`+gate+`"`, 1)
	if r := run(t, root, nil, "plan", "--file", writePlan(t, plan)); r.code != ExitOK {
		t.Fatalf("plan: %+v", r)
	}
	if r := run(t, root, nil, "plan", "approve", "g2"); r.code != ExitOK {
		t.Fatalf("approve plan: %+v", r)
	}
	return root, addRemote(t, root)
}

// ldpLandDuringGate waits for a's gate to start after its restack in the keeper pass, then
// lands a as another step of the same pass would: its claim is released and it is landed.
// It gives up when ctx (the test's testenv.HangContext) ends, or at once when runEnded, closed
// once mill run returned, is closed before the gate started.
func ldpLandDuringGate(ctx context.Context, s *store.Store, dir string, runEnded <-chan struct{}) error {
	tick := time.NewTicker(5 * time.Millisecond)
	defer tick.Stop()
	started := func() bool {
		_, err := os.Stat(filepath.Join(dir, "started"))
		return err == nil
	}
	for !started() {
		select {
		case <-runEnded:
			if !started() { // the gate may have started just before the run returned
				return errors.New("mill run returned while waiting for a's gate to start after its restack in the keeper pass; it can no longer happen")
			}
		case <-ctx.Done():
			return errors.New("a's gate did not start after its restack in the keeper pass before the test binary's deadline")
		case <-tick.C:
		}
	}
	claims, err := s.ClaimedTasks(ctx)
	if err != nil {
		return err
	}
	c, ok := claims["g2/a"]
	if !ok {
		return errors.New("g2/a is not claimed while its gate runs")
	}
	if err := s.ReleaseClaims(ctx, store.Claimer{Owner: c.Owner}, []string{"g2/a"}); err != nil {
		return err
	}
	if err := s.SetTaskStatus(ctx, "g2/a", store.TaskLanded, "", ""); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "landed"), nil, 0o644)
}

func TestRunKeepsWatchingGoalWhenTaskLandsDuringKeeperPass(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	root, bare := ldpRepo(t, dir)
	// The test's own store judges every claim alive: the claim of the test process, which is
	// not a mill binary, is the one to release.
	s, err := store.Open(context.Background(), project.PathsAt(root).DB, store.Options{
		ClaimAlive: func(store.TaskClaim) (bool, error) { return true, nil }})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	landed := make(chan error, 1)
	runEnded := make(chan struct{})
	hang := testenv.HangContext(t)
	hung := runwHung(t) // only a hung watch gets this far
	waits := 0
	wait := func(ctx context.Context, d time.Duration) bool {
		waits++
		switch {
		case waits == 1:
			// main moves w.txt: the next pass restacks a with the resolver.
			f := forge(t, bare)
			forgeCommit(t, f, "w.txt", "main w\n", "main writes w.txt")
			gitC(t, f, "push", "-q", "origin", "main")
			go func() { landed <- ldpLandDuringGate(hang, s, dir, runEnded) }()
		case hung():
			cancel()
		}
		return rwSleep(ctx)
	}
	r := rwRun(t, ctx, root, wait, "run", "g2")
	close(runEnded)
	if waits == 0 {
		// Nothing started the landing, so nothing would send on landed.
		t.Fatalf("mill run returned before its first keep wait, so g2/a was never landed during its gate\nstdout:\n%s\nstderr:\n%s", r.stdout, r.stderr)
	}
	if err := testenv.Receive(t, "the landing of g2/a during its gate", landed); err != nil {
		t.Fatalf("%v\nstdout:\n%s\nstderr:\n%s", err, r.stdout, r.stderr)
	}
	if strings.Contains(r.stderr, "a keeper pass failed") || r.code != ExitOK {
		t.Fatalf("run exit %d; stderr:\n%s\nstdout:\n%s", r.code, r.stderr, r.stdout)
	}
	for _, bad := range []string{"claim is not held", "cannot change status from landed"} {
		if strings.Contains(r.stdout+r.stderr, bad) {
			t.Errorf("output names %q:\n%s\n%s", bad, r.stdout, r.stderr)
		}
	}
	// The watch went on after the pass: another pass marked the goal landed.
	if !strings.Contains(r.stdout, "Landed: g2") {
		t.Errorf("the run ended after %d keep waits, want it to go on after the pass until g2 lands:\n%s", waits, r.stdout)
	}
	if !strings.Contains(r.stdout, "g2/a: skipped: landed during the pass") {
		t.Errorf("output lacks the skip of g2/a:\n%s", r.stdout)
	}
}
