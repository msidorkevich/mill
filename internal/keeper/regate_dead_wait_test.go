package keeper

import (
	"context"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/gatecmd"
	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/store"
)

// rdwOutOfDate returns a ci-green g1/a on main whose gated head has a commit (more.txt) that
// its published commit lacks. Passes run with QueueWork.
func rdwOutOfDate(t *testing.T) *readyEnv {
	t.Helper()
	r := readySetup(t)
	r.o.QueueWork = true
	r.publishA(t, store.TaskCIGreen)
	rdwSetGate(t, r, r.moveHeadPastPublished(t))
	return r
}

// rdwUpToDate returns a ci-green g1/a on main whose published commit is the net change of its
// gated head on a main that moved on, so that the two trees differ though publish would build
// the published commit again. Passes run with QueueWork.
func rdwUpToDate(t *testing.T) *readyEnv {
	t.Helper()
	r := readySetup(t)
	r.o.QueueWork = true
	tip := r.moveMain(t, "other.txt", "other\n")
	// The new tip is the recorded base while the head still starts at the old one.
	br := kpsBranch(t, r.env)
	br.BaseSHA, br.StartSHA = tip, r.base
	if err := r.o.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
	r.publishA(t, store.TaskCIGreen)
	br = kpsBranch(t, r.env)
	rdwSetGate(t, r, br.HeadSHA)
	if got := git(t, r.root, "rev-parse", br.PublishedSHA+"^"); got != tip {
		t.Fatalf("fixture: published commit is on %s, want the base tip %s", got, tip)
	}
	if treeOf(t, r.root, br.PublishedSHA) == treeOf(t, r.root, br.HeadSHA) {
		t.Fatal("fixture: the published tree equals the head's tree")
	}
	return r
}

// rdwSetGate records gate as the last gated head of g1/a.
func rdwSetGate(t *testing.T, r *readyEnv, gate string) {
	t.Helper()
	br := kpsBranch(t, r.env)
	br.GateSHA = gate
	if err := r.o.Store.SaveBranch(context.Background(), br); err != nil {
		t.Fatal(err)
	}
}

// rdwQueueGate queues a keeper gate command of g1/a at its head.
func rdwQueueGate(t *testing.T, r *readyEnv) {
	t.Helper()
	head := kpsBranch(t, r.env).HeadSHA
	in := gatecmd.Input{Commit: head, TaskID: taskID, Root: r.root, Cmds: []string{"true"}, Fingerprint: "rdw"}
	if _, err := gatecmd.Queue(context.Background(), r.o.Store, in, gateCmdPriority, gateReasonHead+head, time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
	onlyGateCommand(t, r.env, head)
}

// rdwClaimGate claims the queued gate command, which is running then, and returns its id.
func rdwClaimGate(t *testing.T, r *readyEnv) int64 {
	t.Helper()
	cmd, ok, err := r.o.Store.ClaimCommand(context.Background(), store.NewClaimer("gate"), time.Unix(0, 0), store.ClaimFilter{Kinds: []string{store.CommandGate}})
	if err != nil || !ok {
		t.Fatalf("claim = %+v, %v, %v; want the queued gate command", cmd, ok, err)
	}
	return cmd.ID
}

// rdwSkippedGate leaves a skipped keeper gate command of g1/a at its head, and nothing queued.
func rdwSkippedGate(t *testing.T, r *readyEnv) {
	t.Helper()
	rdwQueueGate(t, r)
	if err := r.o.Store.SkipCommand(context.Background(), rdwClaimGate(t, r), "skipped by the test", time.Unix(0, 0)); err != nil {
		t.Fatal(err)
	}
}

// rdwReview returns the commit of g1/a's review branch on the remote.
func rdwReview(t *testing.T, r *readyEnv) string {
	t.Helper()
	return git(t, r.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
}

func TestRegateDeadWaitRepublishesGatedHeadAfterSkippedGate(t *testing.T) {
	t.Parallel()
	r := rdwOutOfDate(t)
	rdwSkippedGate(t, r)
	old := kpsBranch(t, r.env)

	r.pass(t)
	br, remote := kpsBranch(t, r.env), rdwReview(t, r)
	if remote == old.PublishedSHA || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, first publish %s, recorded %s; want the gated head re-published\n%s", remote, old.PublishedSHA, br.PublishedSHA, r.out)
	}
	if br.HeadSHA != old.HeadSHA {
		t.Fatalf("head moved from %s to %s\n%s", old.HeadSHA, br.HeadSHA, r.out)
	}
	if got, want := git(t, r.bare, "diff", remote+"^", remote), git(t, r.root, "diff", r.base, br.HeadSHA); got != want {
		t.Fatalf("review branch changes:\n%s\nwant the head's net change:\n%s", got, want)
	}
}

func TestRegateDeadWaitMarksUpToDatePublishedCommitReadyAfterSkippedGate(t *testing.T) {
	t.Parallel()
	r := rdwUpToDate(t)
	rdwSkippedGate(t, r)
	published := kpsBranch(t, r.env).PublishedSHA

	res := r.pass(t)
	if len(res.ReadyHooks) != 1 || !res.ReadyHooks[0].OK || res.ReadyHooks[0].TaskID != taskID || res.ReadyHooks[0].HeadSHA != published {
		t.Fatalf("hooks = %+v, want one successful ready event at %s\n%s", res.ReadyHooks, published, r.out)
	}
	if n := r.sent(t); n != 1 {
		t.Fatalf("%d ready events sent, want 1\n%s", n, r.out)
	}
	if got, remote := kpsBranch(t, r.env).PublishedSHA, rdwReview(t, r); got != published || remote != published {
		t.Fatalf("published commit = %s, review branch %s; want both left at %s\n%s", got, remote, published, r.out)
	}
}

func TestRegateDeadWaitLeavesTaskWhileGateAtHeadIsQueuedOrRunning(t *testing.T) {
	t.Parallel()
	for name, setup := range map[string]func(*testing.T) *readyEnv{"out of date": rdwOutOfDate, "up to date": rdwUpToDate} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := setup(t)
			published := kpsBranch(t, r.env).PublishedSHA
			rdwQueueGate(t, r)
			check := func(state string) {
				t.Helper()
				res := r.pass(t)
				if got, remote := kpsBranch(t, r.env).PublishedSHA, rdwReview(t, r); got != published || remote != published {
					t.Fatalf("gate %s: published commit = %s, review branch %s; want both left at %s\n%s", state, got, remote, published, r.out)
				}
				if len(res.ReadyHooks) != 0 || r.sent(t) != 0 {
					t.Fatalf("gate %s: hooks = %+v, %d sent; want no ready event\n%s", state, res.ReadyHooks, r.sent(t), r.out)
				}
				q, err := r.o.Store.CommandQueue(context.Background())
				if err != nil || len(q) != 1 || q[0].State != state {
					t.Fatalf("command queue = %+v, %v; want the one gate command still %s", q, err, state)
				}
			}
			check(store.CommandQueued)
			rdwClaimGate(t, r)
			check(store.CommandRunning)
		})
	}
}

func TestRegateDeadWaitReadyLeavesUngatedHeadAfterSkippedGate(t *testing.T) {
	t.Parallel()
	for name, gated := range map[string]bool{"gated at an older head": true, "never gated": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			r := rdwOutOfDate(t)
			gate := ""
			if gated {
				gate = r.head
			}
			rdwSetGate(t, r, gate)
			rdwSkippedGate(t, r)
			published := kpsBranch(t, r.env).PublishedSHA

			if hooks := r.readyPass(t); len(hooks) != 0 || r.sent(t) != 0 {
				t.Fatalf("hooks = %+v, %d sent; want no ready event\n%s", hooks, r.sent(t), r.out)
			}
			if got, remote := kpsBranch(t, r.env).PublishedSHA, rdwReview(t, r); got != published || remote != published {
				t.Fatalf("published commit = %s, review branch %s; want the ungated head not re-published over %s\n%s", got, remote, published, r.out)
			}
		})
	}
}
