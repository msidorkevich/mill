package keeper

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/msidorkevich/mill/internal/publish"
	"github.com/msidorkevich/mill/internal/runner"
	"github.com/msidorkevich/mill/internal/store"
)

// keepResolvePublished sets up the published task g1/a with script and millisecond gate-slot
// polls, and returns the SHA its review branch was first published at.
func keepResolvePublished(t *testing.T, script runner.Script) (*env, string) {
	t.Helper()
	e := setup(t, "grep -q 'main task' shared.txt", script)
	e.o.GateSlotPoll = time.Millisecond
	pr, err := publish.Publish(context.Background(), publish.Options{Store: e.o.Store, Cfg: e.o.Cfg, Paths: e.o.Paths, Host: e.o.Host, TaskID: taskID})
	if err != nil {
		t.Fatal(err)
	}
	return e, pr.SHA
}

// keepResolveScript resolves the conflict and passes the verifier once each.
func keepResolveScript() runner.Script {
	return runner.Script{
		runner.RoleResolver: {resolverStep(map[string]string{"shared.txt": resolved})},
		runner.RoleVerifier: {verdictStep("pass")},
	}
}

// keepResolveAssertRepublished checks the task is published again, its review branch is at
// its new head (not at first), and its recorded base is tip.
func (e *env) keepResolveAssertRepublished(t *testing.T, first, tip string) {
	t.Helper()
	ctx := context.Background()
	tk, _ := e.o.Store.GetTask(ctx, taskID)
	if tk.Status != store.TaskPublished || tk.RestackBlockedFrom != "" {
		t.Fatalf("task = %s from %q (%q)\n%s", tk.Status, tk.RestackBlockedFrom, tk.Reason, e.out)
	}
	head := git(t, e.wt, "rev-parse", "HEAD")
	br, _ := e.o.Store.GetBranch(ctx, taskID)
	if br.HeadSHA != head || br.GateSHA != head || br.BaseSHA != tip || br.StartSHA != tip {
		t.Fatalf("branch = %+v, worktree head %s, base tip %s", br, head, tip)
	}
	if got := git(t, e.wt, "show", "HEAD:shared.txt"); got+"\n" != resolved {
		t.Fatalf("shared.txt = %q", got)
	}
	remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID))
	if remote == first || remote != br.PublishedSHA {
		t.Fatalf("review branch = %s, first published %s, recorded %s", remote, first, br.PublishedSHA)
	}
	if git(t, e.root, "rev-parse", remote+"^{tree}") != git(t, e.root, "rev-parse", head+"^{tree}") {
		t.Fatalf("re-published tree differs from the new head")
	}
}

// keepResolveOrigins returns the origins of the task's attempts by role.
func (e *env) keepResolveOrigins(t *testing.T) map[string][]string {
	t.Helper()
	atts, err := e.o.Store.Attempts(context.Background(), taskID)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string][]string{}
	for _, a := range atts {
		got[a.Role] = append(got[a.Role], a.Origin)
	}
	return got
}

func TestKeepResolvesSyncBlockedBaseConflictAndRepublishes(t *testing.T) {
	t.Parallel()
	e, first := keepResolvePublished(t, keepResolveScript())
	tip := e.moveMain(t, "shared.txt", mainSide)
	if err := e.o.Store.BlockRestack(context.Background(), taskID, store.TaskPublished,
		"sync: restacking onto main conflicts in shared.txt; the branch is unchanged"); err != nil {
		t.Fatal(err)
	}

	res := e.pass(t)
	if len(res.Blocked) != 0 || len(res.Sync.Blocked) != 0 || len(res.Sync.Restored) != 1 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if r, v := e.roleCalls(runner.RoleResolver), e.roleCalls(runner.RoleVerifier); r != 1 || v != 1 {
		t.Fatalf("resolver calls %d, verifier calls %d; want 1 each\n%s", r, v, e.out)
	}
	origins := e.keepResolveOrigins(t)
	for _, role := range []string{"resolver", "verifier"} {
		if o := origins[role]; len(o) != 1 || o[0] != store.OriginKeepResolve {
			t.Errorf("%s attempt origins = %v, want [%s]", role, o, store.OriginKeepResolve)
		}
	}
	e.keepResolveAssertRepublished(t, first, tip)
}

func TestKeepRestacksResolvesAndRepublishesPublishedTaskConflictingWithBase(t *testing.T) {
	t.Parallel()
	e, first := keepResolvePublished(t, keepResolveScript())
	// Another task merged into main, changing the line the task changes.
	tip := e.moveMain(t, "shared.txt", mainSide)

	res := e.pass(t)
	if len(res.Rebased) != 1 || res.Rebased[0].ResolvedBy != ResolvedByAgent || len(res.Republished) != 1 || len(res.Blocked) != 0 {
		t.Fatalf("result = %+v\n%s", res, e.out)
	}
	if r, v := e.roleCalls(runner.RoleResolver), e.roleCalls(runner.RoleVerifier); r != 1 || v != 1 {
		t.Fatalf("resolver calls %d, verifier calls %d; want 1 each\n%s", r, v, e.out)
	}
	if e.keeperGates(t) != 1 {
		t.Fatalf("keeper gate runs = %d, want 1", e.keeperGates(t))
	}
	if o := e.keepResolveOrigins(t)["resolver"]; len(o) != 1 || o[0] != store.OriginKeepResolve {
		t.Errorf("resolver attempt origins = %v, want [%s]", o, store.OriginKeepResolve)
	}
	if by := e.restackedBy(t); len(by) != 1 {
		t.Errorf("task-restacked events = %d, want 1", len(by))
	}
	e.keepResolveAssertRepublished(t, first, tip)
}

func TestKeepResolverFailureBlocksWithResolverSummary(t *testing.T) {
	t.Parallel()
	for name, blocked := range map[string]bool{"blocked by sync": true, "published": false} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			step := resolverStep(nil) // leaves the conflict markers
			step.Output = []byte(`{"summary":"could not merge the two lines","resolved":[]}`)
			e, first := keepResolvePublished(t, runner.Script{runner.RoleResolver: {step}})
			e.moveMain(t, "shared.txt", mainSide)
			if blocked {
				if err := e.o.Store.BlockRestack(context.Background(), taskID, store.TaskPublished, "sync: restacking onto main conflicts in shared.txt"); err != nil {
					t.Fatal(err)
				}
			}

			res := e.pass(t)
			all := append(append([]Blocked{}, res.Blocked...), func() (b []Blocked) {
				for _, s := range res.Sync.Blocked {
					b = append(b, Blocked{TaskID: s.TaskID, Reason: s.Reason})
				}
				return b
			}()...)
			if len(all) != 1 || len(res.Rebased) != 0 || len(res.Republished) != 0 {
				t.Fatalf("result = %+v\n%s", res, e.out)
			}
			reason := all[0].Reason
			if !strings.Contains(reason, "could not merge the two lines") || !strings.Contains(reason, "shared.txt") ||
				!strings.Contains(reason, "run `mill keep` or `mill run --retry-blocked` to try again") || strings.Contains(reason, "by hand") {
				t.Fatalf("reason = %q", reason)
			}
			if n := e.roleCalls(runner.RoleResolver); n != 1 {
				t.Fatalf("resolver calls = %d, want 1\n%s", n, e.out)
			}
			if o := e.keepResolveOrigins(t)["resolver"]; len(o) != 1 || o[0] != store.OriginKeepResolve {
				t.Errorf("resolver attempt origins = %v, want [%s]", o, store.OriginKeepResolve)
			}
			tk, _ := e.o.Store.GetTask(context.Background(), taskID)
			if tk.Status != store.TaskBlocked || tk.RestackBlockedFrom != store.TaskPublished || tk.Reason != reason {
				t.Fatalf("task = %s from %q: %q", tk.Status, tk.RestackBlockedFrom, tk.Reason)
			}
			e.assertUnchanged(t)
			if remote := git(t, e.bare, "rev-parse", "refs/heads/"+publish.ReviewRef(taskID)); remote != first {
				t.Fatalf("review branch = %s, want it left at %s", remote, first)
			}
		})
	}
}
