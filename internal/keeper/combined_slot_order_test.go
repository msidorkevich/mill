package keeper

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/config"
	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/testenv"
)

// queuedProbe returns the probe gate command the combined check queued, once it is queued.
func queuedProbe(t *testing.T, e *combinedEnv, end testenv.End) store.Command {
	t.Helper()
	var got store.Command
	testenv.EventuallyUntil(t, "the combined check to queue its probe", func() bool {
		q, err := e.o.Store.CommandQueue(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range q {
			if c.Kind == store.CommandGate && c.State == store.CommandQueued {
				got = c
				return true
			}
		}
		return false
	}, end)
	return got
}

// runQueuedGates claims and runs the gate commands of e's store as an executor would, until
// done closes.
func runQueuedGates(t *testing.T, e *combinedEnv, done <-chan struct{}) {
	d := gatecmd.Deps{Store: e.o.Store, Config: func() config.Config { return e.o.Cfg }, Paths: e.o.Paths,
		Host: host.NewExec(), Home: t.TempDir()}
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
		}
		c, ok, err := e.o.Store.ClaimCommand(context.Background(), store.NewClaimer("gate"), time.Now(), store.ClaimAll())
		if err != nil {
			t.Error(err)
			return
		}
		if !ok {
			continue
		}
		if _, err := gatecmd.RunQueued(context.Background(), d, c); err != nil {
			t.Error(err)
			return
		}
	}
}

// refExists reports whether ref exists in e's repository.
func refExists(t *testing.T, e *combinedEnv, ref string) bool {
	t.Helper()
	return strings.TrimSpace(git(t, e.root, "for-each-ref", "--format=%(refname)", ref)) != ""
}

func TestCombinedProbeQueuesCombinedCheckGateCommandOnKeptCommit(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "true", []string{"a", "b"}, nil)
	e.o.QueueWork = true
	e.o.GateSlotPoll = time.Millisecond
	obs := claimObserver(t, e)
	done, end := claimProbeRun(context.Background(), e)

	c := queuedProbe(t, e, end)
	var in gatecmd.Input
	if err := json.Unmarshal(c.Input, &in); err != nil {
		t.Fatal(err)
	}
	if c.TaskID != "" || c.Priority != 1 || in.Label != "combined check" {
		t.Fatalf("probe command = task %q priority %d label %q, want a repository gate labelled \"combined check\" of priority 1", c.TaskID, c.Priority, in.Label)
	}
	if kept := strings.TrimSpace(git(t, e.root, "rev-parse", "refs/mill/combined/1")); kept != in.Commit {
		t.Fatalf("refs/mill/combined/1 = %s, want the probe's commit %s", kept, in.Commit)
	}
	if claims := claimsOn(t, obs); len(claims) != 0 {
		t.Fatalf("claims while the probe is queued = %v, want none", claims)
	}

	stop := make(chan struct{})
	served := make(chan struct{})
	go func() {
		defer close(served)
		runQueuedGates(t, e, stop)
	}()
	r := testenv.Receive(t, "the end of the combined check", done)
	close(stop)
	<-served
	if r.err != nil || !r.res.Passed {
		t.Fatalf("Combined = %+v, %v\n%s", r.res, r.err, e.out)
	}
	if refExists(t, e, "refs/mill/combined/") {
		t.Fatalf("refs/mill/combined/ still holds a ref after the check:\n%s", git(t, e.root, "for-each-ref", "refs/mill/combined/"))
	}
}

func TestCombinedProbeCommandRedDecidesVerdict(t *testing.T) {
	t.Parallel()
	e := combinedSetup(t, "test ! -f b.txt", []string{"a", "b"}, nil)
	e.o.QueueWork = true
	e.o.GateSlotPoll = time.Millisecond
	done, _ := claimProbeRun(context.Background(), e)
	stop := make(chan struct{})
	served := make(chan struct{})
	go func() {
		defer close(served)
		runQueuedGates(t, e, stop)
	}()
	r := testenv.Receive(t, "the end of the combined check", done)
	close(stop)
	<-served
	if r.err != nil || r.res.Passed || r.res.Culprit != "g1/b" || r.res.Verdict != "alone" {
		t.Fatalf("Combined = %+v, %v, want g1/b red alone\n%s", r.res, r.err, e.out)
	}
	if refExists(t, e, "refs/mill/combined/") {
		t.Fatal("refs/mill/combined/ still holds a ref after the check")
	}
}
