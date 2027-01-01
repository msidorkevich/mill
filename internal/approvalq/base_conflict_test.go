package approvalq

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/msidorkevich/mill/internal/budget"
	"github.com/msidorkevich/mill/internal/claimwork"
	"github.com/msidorkevich/mill/internal/gitx"
	"github.com/msidorkevich/mill/internal/host"
	"github.com/msidorkevich/mill/internal/store"
	"github.com/msidorkevich/mill/internal/storetest"
	"github.com/msidorkevich/mill/internal/taskmove"
)

// dmcSetup is setup in manual mode with task a approved at attempt 1 and conflicting with a
// commit pushed to main since.
func dmcSetup(t *testing.T) (*env, string) {
	t.Helper()
	e := setup(t, "manual")
	a := e.id("a")
	if err := e.s.ApproveTask(context.Background(), a, 1); err != nil {
		t.Fatal(err)
	}
	dmcAdvanceMain(t, e, "main\n")
	return e, a
}

// dmcAdvanceMain pushes a commit to main that writes content to a.txt.
func dmcAdvanceMain(t *testing.T, e *env, content string) {
	t.Helper()
	writeCommit(t, e.root, "a.txt", content, "main changes a.txt")
	git(t, e.root, "push", "-q", "origin", "main")
}

// dmcDrain drains task ids with move as Options.Move and returns the number of its calls. Each
// call must hold the task's claim.
func dmcDrain(ctx context.Context, t *testing.T, e *env, move func(context.Context, store.Task) error, ids ...string) (Result, int, error) {
	t.Helper()
	w := &claimwork.Worker{Store: e.s, Claimer: store.NewClaimer("test"), Out: e.out, Cfg: e.cfg, Paths: e.paths,
		Host: host.NewExec(), Who: "test", Verb: "rebased"}
	calls := 0
	res, err := Drain(ctx, Options{Store: e.s, Cfg: e.cfg, Worker: w, Goal: e.goal, TaskIDs: ids, Out: e.out,
		Move: func(ctx context.Context, tk store.Task) error {
			calls++
			if held, err := e.s.HoldsClaim(ctx, w.Claimer, tk.ID); err != nil || !held {
				t.Errorf("claim of %s held during Move = %v, %v; want held", tk.ID, held, err)
			}
			return move(ctx, tk)
		}})
	return res, calls, err
}

// dmcResolve returns a Move that puts the task's change on the tip of main as a resolution
// does: the gate passed at the new head, and the resolver and the verifier added attempts.
func dmcResolve(t *testing.T, e *env) func(context.Context, store.Task) error {
	return dmcResolveFrom(t, e, 2)
}

// dmcResolveFrom is dmcResolve with the resolver as attempt n and the verifier as the next one.
func dmcResolveFrom(t *testing.T, e *env, n int) func(context.Context, store.Task) error {
	return func(ctx context.Context, tk store.Task) error {
		br, err := e.s.GetBranch(ctx, tk.ID)
		if err != nil {
			return err
		}
		tip := git(t, e.root, "rev-parse", "main")
		git(t, br.Worktree, "reset", "-q", "--hard", tip)
		head := writeCommit(t, br.Worktree, "a.txt", "main\na\n", "work on a")
		br.BaseSHA, br.StartSHA, br.HeadSHA, br.GateSHA = tip, tip, head, head
		if err := e.s.SaveBranch(ctx, br); err != nil {
			return err
		}
		e.finishAttempt(t, tk.ID, n, "resolver", head)
		e.finishAttempt(t, tk.ID, n+1, "verifier", head)
		return nil
	}
}

// dmcWantPublishBlock checks that task a is a publish block of attempt 1, still approved.
func dmcWantPublishBlock(t *testing.T, e *env) store.Task {
	t.Helper()
	tk := e.task(t, "a")
	if tk.Status != store.TaskBlocked || tk.PublishBlocked != 1 || !tk.Approved {
		t.Errorf("a = status %s publish blocked %d approved %v (%q), want an approved publish block of attempt 1",
			tk.Status, tk.PublishBlocked, tk.Approved, tk.Reason)
	}
	return tk
}

// dmcWantQueued checks that task a is verified, without a block reason, and approved at attempt.
func dmcWantQueued(t *testing.T, e *env, attempt int) {
	t.Helper()
	tk := e.task(t, "a")
	if tk.Status != store.TaskVerified || !tk.Approved || tk.ApprovedAttempt != attempt || tk.Reason != "" {
		t.Errorf("a = status %s approved %v at %d (%q), want verified and approved at %d", tk.Status, tk.Approved, tk.ApprovedAttempt, tk.Reason, attempt)
	}
}

func TestDrainMovesBaseConflictAndPublishesInSameDrain(t *testing.T) {
	t.Parallel()
	e, a := dmcSetup(t)
	res, calls, err := dmcDrain(context.Background(), t, e, dmcResolve(t, e), a)
	if err != nil || calls != 1 || len(res.Published) != 1 || res.Published[0].TaskID != a {
		t.Fatalf("drain = %+v, %v after %d moves; want a published after one\nlog:\n%s", res, err, calls, e.out)
	}
	if tk := e.task(t, "a"); tk.Status != store.TaskPublished || !tk.Approved || tk.ApprovedAttempt != 3 {
		t.Errorf("a = status %s approved %v at %d, want published with its approval at attempt 3", tk.Status, tk.Approved, tk.ApprovedAttempt)
	}
	if got := git(t, e.bare, "show", "refs/heads/review/"+a+":a.txt"); strings.TrimSpace(got) != "main\na" {
		t.Errorf("published a.txt = %q, want the resolution", got)
	}
}

func TestDrainBaseConflictWithoutAgentSlotWaitsForLaterDrain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e, a := dmcSetup(t)
	for pass := 1; pass <= 2; pass++ {
		res, calls, err := dmcDrain(ctx, t, e, func(context.Context, store.Task) error {
			return fmt.Errorf("moving: %w", taskmove.ErrNoAgentSlot)
		}, a)
		if err != nil || calls != 1 || len(res.Published) != 0 || len(res.Waiting) != 1 || res.Waiting[0].TaskID != a {
			t.Fatalf("pass %d: drain = %+v, %v after %d moves; want a waiting\nlog:\n%s", pass, res, err, calls, e.out)
		}
		for _, want := range []string{"conflicts with the base", "free agent slot (max_parallel)"} {
			if !strings.Contains(res.Waiting[0].Reason, want) {
				t.Errorf("waiting reason = %q, want it to contain %q", res.Waiting[0].Reason, want)
			}
		}
		want := store.Wait{Kind: store.WaitSlot, Ref: store.WaitSlotAgents, For: store.WaitForResolve}
		if got, err := e.s.ApprovalWaits(ctx, []string{a}); err != nil || !got[a].Equal(want) || !res.Waiting[0].Wait.Equal(want) {
			t.Errorf("recorded wait = %+v, %v, returned %+v; want %+v", got[a], err, res.Waiting[0].Wait, want)
		}
		dmcWantQueued(t, e, 1)
		if got, err := e.s.ApprovalWaits(ctx, []string{a}); err != nil || got[a].Text() != res.Waiting[0].Reason {
			t.Errorf("recorded waiting reason = %q, %v; want %q", got[a].Text(), err, res.Waiting[0].Reason)
		}
	}
	if got := awrWaitingEvents(t, e.s, a); len(got) != 1 {
		t.Errorf("waiting events = %q, want one for both passes", got)
	}
	res, _, err := dmcDrain(ctx, t, e, dmcResolve(t, e), a)
	if err != nil || len(res.Published) != 1 || len(res.Waiting) != 0 {
		t.Fatalf("later drain = %+v, %v; want a published\nlog:\n%s", res, err, e.out)
	}
}

func TestDrainFailedConflictResolutionIsPublishBlock(t *testing.T) {
	t.Parallel()
	const failure = "test: moving onto main failed at the resolver: it gave up"
	for _, tc := range []struct {
		name string
		move func(e *env) func(context.Context, store.Task) error
		want string
	}{
		{"blocked by the move", func(e *env) func(context.Context, store.Task) error {
			return func(ctx context.Context, tk store.Task) error {
				// As taskmove does: it blocks the task plainly itself.
				if err := e.s.SetTaskStatus(ctx, tk.ID, store.TaskBlocked, "", failure); err != nil {
					return err
				}
				return &taskmove.BlockedError{Task: tk.ID, Reason: failure}
			}
		}, failure},
		{"no resolver", func(e *env) func(context.Context, store.Task) error {
			return func(ctx context.Context, tk store.Task) error {
				_, err := taskmove.Move(ctx, e.s, e.cfg, e.paths, tk, nil)
				return err
			}
		}, "conflicts in a.txt"},
		{"other error", func(*env) func(context.Context, store.Task) error {
			return func(context.Context, store.Task) error { return errors.New("the disk is full") }
		}, "the disk is full"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, a := dmcSetup(t)
			res, calls, err := dmcDrain(context.Background(), t, e, tc.move(e), a)
			if err != nil || calls != 1 || len(res.Published)+len(res.Waiting) != 0 {
				t.Fatalf("drain = %+v, %v after %d moves; want a blocked\nlog:\n%s", res, err, calls, e.out)
			}
			tk := dmcWantPublishBlock(t, e)
			if !strings.Contains(tk.Reason, tc.want) || strings.Contains(tk.Reason, "mill review changes") {
				t.Errorf("reason = %q, want %q without the send-back recipe", tk.Reason, tc.want)
			}
		})
	}
}

func TestDrainOwnChangeConflictWithParentBranchDoesNotMove(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	e := setup(t, "manual")
	a, b := e.id("a"), e.id("b")
	// The parent got b.txt too and is published as a squash. b's branch holds the parent's
	// head, but b's own change, from its recorded start, still adds b.txt.
	bra, err := e.s.GetBranch(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	brb, err := e.s.GetBranch(ctx, b)
	if err != nil {
		t.Fatal(err)
	}
	bra.HeadSHA = writeCommit(t, bra.Worktree, "b.txt", "parent\n", "parent adds b.txt")
	bra.GateSHA = bra.HeadSHA
	git(t, brb.Worktree, "merge", "-q", "-s", "ours", "-m", "hold the parent", bra.HeadSHA)
	brb.HeadSHA = git(t, brb.Worktree, "rev-parse", "HEAD")
	brb.GateSHA = brb.HeadSHA
	for _, br := range []store.Branch{bra, brb} {
		if err := e.s.SaveBranch(ctx, br); err != nil {
			t.Fatal(err)
		}
	}
	review := git(t, e.root, "commit-tree", bra.HeadSHA+"^{tree}", "-p", "main", "-m", "squash of a")
	git(t, e.root, "push", "-q", "origin", review+":refs/heads/review/"+a)
	if err := e.s.SetBranchPublished(ctx, a, "review/"+a, review); err != nil {
		t.Fatal(err)
	}
	storetest.SetStatus(t, e.s, a, store.TaskPublished)
	if err := e.s.ApproveTask(ctx, b, 1); err != nil {
		t.Fatal(err)
	}
	_, calls, err := dmcDrain(ctx, t, e, func(context.Context, store.Task) error { return nil }, b)
	if err != nil || calls != 0 {
		t.Fatalf("drain = %v after %d moves, want none\nlog:\n%s", err, calls, e.out)
	}
	if tk := e.task(t, "b"); tk.Status != store.TaskBlocked || tk.PublishBlocked != 1 || !strings.Contains(tk.Reason, "the own change of "+b) {
		t.Errorf("b = %s, publish blocked %d (%q), want a publish block by its own-change conflict", tk.Status, tk.PublishBlocked, tk.Reason)
	}
}

func TestDrainConflictRemainingAfterMoveBlocksAfterOneMove(t *testing.T) {
	t.Parallel()
	e, a := dmcSetup(t)
	// An up-to-date move: it changes nothing and the conflict stays.
	res, calls, err := dmcDrain(context.Background(), t, e, func(context.Context, store.Task) error { return nil }, a)
	if err != nil || calls != 1 || len(res.Published)+len(res.Waiting) != 0 {
		t.Fatalf("drain = %+v, %v after %d moves; want a blocked after one\nlog:\n%s", res, err, calls, e.out)
	}
	if tk := dmcWantPublishBlock(t, e); !strings.Contains(tk.Reason, "conflicts with origin/main in a.txt") {
		t.Errorf("reason = %q, want it to name the conflict", tk.Reason)
	}
}

func TestDrainBaseConflictWithoutMoveKeepsSendBackReason(t *testing.T) {
	t.Parallel()
	e, a := dmcSetup(t)
	e.drain(t, a)
	tk := dmcWantPublishBlock(t, e)
	if !strings.HasPrefix(tk.Reason, "publishing the approved task failed: refused (") || !strings.Contains(tk.Reason, "mill review changes "+a) {
		t.Errorf("reason = %q, want the refusal with the send-back recipe", tk.Reason)
	}
}

func TestDrainRedGateAfterConflictMoveIsPlainBlock(t *testing.T) {
	t.Parallel()
	e, a := dmcSetup(t)
	e.cfg.CheckCmd = "false"
	resolve := dmcResolve(t, e)
	_, calls, err := dmcDrain(context.Background(), t, e, func(ctx context.Context, tk store.Task) error {
		if err := resolve(ctx, tk); err != nil {
			return err
		}
		return e.s.SetBranchGate(ctx, tk.ID, "") // moved without a gate at the new head
	}, a)
	if err != nil || calls != 1 {
		t.Fatalf("drain = %v after %d moves\nlog:\n%s", err, calls, e.out)
	}
	if tk := e.task(t, "a"); tk.Status != store.TaskBlocked || tk.PublishBlocked != 0 || !strings.Contains(tk.Reason, "the gate was re-run at") {
		t.Errorf("a = %s, publish blocked %d (%q), want a plain block by the red gate", tk.Status, tk.PublishBlocked, tk.Reason)
	}
}

// dmcCancelledAttempt records attempt n of role as a run the interrupt stopped.
func dmcCancelledAttempt(t *testing.T, e *env, id string, n int, role string) {
	t.Helper()
	ctx := context.Background()
	aid, err := e.s.StartAttempt(ctx, id, n, role)
	if err != nil {
		t.Fatal(err)
	}
	if err := e.s.FinishAttempt(ctx, aid, "cancelled", budget.Usage{}, false, "", ""); err != nil {
		t.Fatal(err)
	}
}

func TestDrainCancelledDuringConflictMoveLeavesTaskQueued(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		move     func(t *testing.T, e *env, ctx context.Context, tk store.Task) error // up to the cancel
		approved int                                                                  // the attempt approved afterwards
		moved    bool                                                                 // the move's head stays
	}{
		{"before the resolver started", func(*testing.T, *env, context.Context, store.Task) error {
			return errors.New("interrupted")
		}, 1, false},
		{"while the resolver ran", func(t *testing.T, e *env, _ context.Context, tk store.Task) error {
			dmcCancelledAttempt(t, e, tk.ID, 2, "resolver")
			return errors.New("run the resolver: interrupted")
		}, 2, false},
		{"while the verifier ran", func(t *testing.T, e *env, ctx context.Context, tk store.Task) error {
			// As restack.Move does: the unchecked resolution is recorded before the verifier runs.
			br, err := e.s.GetBranch(ctx, tk.ID)
			if err != nil {
				return err
			}
			tip := git(t, e.root, "rev-parse", "main")
			git(t, br.Worktree, "reset", "-q", "--hard", tip)
			br.BaseSHA, br.StartSHA = tip, tip
			br.HeadSHA = writeCommit(t, br.Worktree, "a.txt", "unchecked\n", "work on a")
			if err := e.s.SetBranchHead(ctx, br); err != nil {
				return err
			}
			e.finishAttempt(t, tk.ID, 2, "resolver", br.HeadSHA)
			dmcCancelledAttempt(t, e, tk.ID, 3, "verifier")
			return errors.New("the verifier: interrupted")
		}, 3, false},
		{"as the move succeeded", func(t *testing.T, e *env, ctx context.Context, tk store.Task) error {
			return dmcResolve(t, e)(ctx, tk)
		}, 3, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			e, a := dmcSetup(t)
			before, err := e.s.GetBranch(context.Background(), a)
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			_, calls, err := dmcDrain(ctx, t, e, func(ctx context.Context, tk store.Task) error {
				defer cancel()
				return tc.move(t, e, ctx, tk)
			}, a)
			if !errors.Is(err, context.Canceled) || calls != 1 {
				t.Fatalf("drain = %v after %d moves, want the cancellation", err, calls)
			}
			dmcWantQueued(t, e, tc.approved)
			after, err := e.s.GetBranch(context.Background(), a)
			if err != nil {
				t.Fatal(err)
			}
			if head := git(t, after.Worktree, "rev-parse", "HEAD"); head != after.HeadSHA || (head != before.HeadSHA) != tc.moved {
				t.Errorf("branch at %s, recorded %s, was %s; want moved = %v", head, after.HeadSHA, before.HeadSHA, tc.moved)
			}

			// A later drain still finds it approved: it moves it unless that is done, and publishes it.
			res, calls, err := dmcDrain(context.Background(), t, e, func(ctx context.Context, tk store.Task) error {
				return dmcResolveFrom(t, e, tc.approved+1)(ctx, tk)
			}, a)
			if err != nil || len(res.Published) != 1 || (calls == 0) != tc.moved {
				t.Fatalf("later drain = %+v, %v after %d moves; want a published\nlog:\n%s", res, err, calls, e.out)
			}
			if got := git(t, e.bare, "show", "refs/heads/review/"+a+":a.txt"); strings.TrimSpace(got) != "main\na" {
				t.Errorf("published a.txt = %q, want the checked resolution", got)
			}
		})
	}
}

// dmcCancelHost cancels the drain when the gate starts its first command.
type dmcCancelHost struct {
	host.Host
	cancel context.CancelFunc
}

func (h dmcCancelHost) Start(ctx context.Context, spec host.ProcSpec) (host.Handle, error) {
	h.cancel()
	return h.Host.Start(ctx, spec)
}

func TestDrainCancelledDuringPublishAfterConflictMoveLeavesTaskQueued(t *testing.T) {
	t.Parallel()
	e, a := dmcSetup(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	resolve := dmcResolve(t, e)
	// The move succeeds; the publish after it is cancelled while its gate runs.
	w := &claimwork.Worker{Store: e.s, Claimer: store.NewClaimer("test"), Out: e.out, Cfg: e.cfg, Paths: e.paths,
		Host: dmcCancelHost{Host: host.NewExec(), cancel: cancel}, Who: "test", Verb: "rebased"}
	_, err := Drain(ctx, Options{Store: e.s, Cfg: e.cfg, Worker: w, Goal: e.goal, TaskIDs: []string{a}, Out: e.out,
		Move: func(ctx context.Context, tk store.Task) error {
			if err := resolve(ctx, tk); err != nil {
				return err
			}
			return e.s.SetBranchGate(ctx, tk.ID, "")
		}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("drain = %v, want the cancellation\nlog:\n%s", err, e.out)
	}
	if tk := e.task(t, "a"); tk.Status != store.TaskVerified || !tk.Approved || tk.ApprovedAttempt != 3 {
		t.Errorf("a = %s approved %v at %d (%q), want verified and approved at 3", tk.Status, tk.Approved, tk.ApprovedAttempt, tk.Reason)
	}
	if _, err := gitx.Run(context.Background(), e.bare, "rev-parse", "--verify", "--quiet", "refs/heads/review/"+a); err == nil {
		t.Errorf("review/%s was pushed, want no push", a)
	}
}
